//go:build integration

package store_test

// Tracker TR-01 against real Postgres: an accepted BNK-03 statement becomes the treasury account's bank balance through the
// real consumer, the real inbox and the real store, once per event, only when the statement is that account's, and the
// latest balance is decided by the statement date, then by arrival.

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/events"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

func tr01Event(t *testing.T, eventID, tenant, entity, account, currency, closing, date string) []byte {
	t.Helper()
	data := json.RawMessage(`{"statement_id":"stmt-` + eventID + `","connection_id":"conn-1","tenant_id":"` + tenant +
		`","legal_entity_id":"` + entity + `","bank_account_id":"` + account + `","closing_balance":` + closing +
		`,"opening_balance":0,"currency":"` + currency + `","statement_date":"` + date + `T00:00:00Z","accepted_at":"2026-12-16T00:00:00Z"}`)
	b, err := json.Marshal(map[string]any{"id": eventID, "type": "com.zoikosuite.banking.bank-statement.accepted", "tenantid": tenant,
		"residencyregion": "uk", "classification": "confidential", "data": data})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func tr01InboxState(t *testing.T, tenant, eventID string) string {
	t.Helper()
	var st string
	_ = testStore.InTx(context.Background(), tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT state FROM eventing_inbox WHERE tenant_id = $1 AND event_id = $2`, tenant, eventID).Scan(&st)
	})
	return st
}

func tr01Balances(t *testing.T, tenant, account string) int {
	t.Helper()
	var n int
	if err := testStore.InTx(context.Background(), tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM cash_balances WHERE tenant_id = $1 AND bank_account_id::text = $2`, tenant, account).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func sameAmount(t *testing.T, got, want string) bool {
	t.Helper()
	g, ok1 := new(big.Rat).SetString(got)
	w, ok2 := new(big.Rat).SetString(want)
	return ok1 && ok2 && g.Cmp(w) == 0
}

func TestTR01_AnAcceptedStatementBecomesTheAccountsBalance(t *testing.T) {
	cleanTables(t)
	ctx := context.Background()
	tenant, entity := uuid.NewString(), uuid.NewString()
	acct := newTestAccount(tenant, entity)
	if _, err := createBankAccount(t, testStore, svcmiddleware.WithTenant(ctx, tenant), acct); err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(testStore, events.ConsumerName, inbox.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ib.SetRegion("uk")
	c := events.NewBankStatementConsumer(zap.NewNop(), testStore, nil, ib)
	c.SetRetryDelay(0)
	tctx := svcmiddleware.WithTenant(ctx, tenant)

	// the statement is the account's: recorded, once
	ev := tr01Event(t, uuid.NewString(), tenant, entity, acct.BankAccountID, "USD", "12345.67", "2026-12-01")
	for i := 0; i < 2; i++ {
		if err := c.Handle(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if n := tr01Balances(t, tenant, acct.BankAccountID); n != 1 {
		t.Fatalf("one balance per accepted statement, however often it is delivered: %d", n)
	}
	bal, err := testStore.GetLatestCashBalance(tctx, acct.BankAccountID)
	if err != nil || bal == nil || !sameAmount(t, string(bal.LedgerBalance), "12345.67") {
		t.Fatalf("the statement's closing balance: %+v %v", bal, err)
	}

	// statements that are not the account's are held for repair and change nothing
	for name, e := range map[string]struct{ tenant, entity, currency string }{
		"another currency":     {tenant, entity, "EUR"},
		"another legal entity": {tenant, uuid.NewString(), "USD"},
		"another tenant":       {uuid.NewString(), entity, "USD"},
	} {
		id := uuid.NewString()
		if err := c.Handle(ctx, tr01Event(t, id, e.tenant, e.entity, acct.BankAccountID, e.currency, "1.00", "2026-12-02")); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if st := tr01InboxState(t, e.tenant, id); st != inbox.StateQuarantine {
			t.Errorf("%s: held for repair, got %q", name, st)
		}
	}
	if n := tr01Balances(t, tenant, acct.BankAccountID); n != 1 {
		t.Fatalf("a statement that is not the account's wrote a balance: %d", n)
	}

	// two statements of one date: the later arrival is the account's balance, in both reads
	if err := c.Handle(ctx, tr01Event(t, uuid.NewString(), tenant, entity, acct.BankAccountID, "USD", "500.00", "2026-12-05")); err != nil {
		t.Fatal(err)
	}
	if err := c.Handle(ctx, tr01Event(t, uuid.NewString(), tenant, entity, acct.BankAccountID, "USD", "750.25", "2026-12-05")); err != nil {
		t.Fatal(err)
	}
	// and an older statement arriving late does not replace them
	if err := c.Handle(ctx, tr01Event(t, uuid.NewString(), tenant, entity, acct.BankAccountID, "USD", "9.99", "2026-11-20")); err != nil {
		t.Fatal(err)
	}
	bal, err = testStore.GetLatestCashBalance(tctx, acct.BankAccountID)
	if err != nil || !sameAmount(t, string(bal.LedgerBalance), "750.25") {
		t.Fatalf("latest by statement date, then by arrival: %+v %v", bal, err)
	}
	m, err := testStore.GetLatestCashBalances(tctx, []string{acct.BankAccountID})
	if err != nil || m[acct.BankAccountID] == nil || !sameAmount(t, string(m[acct.BankAccountID].LedgerBalance), "750.25") {
		t.Fatalf("the batch read agrees: %+v %v", m[acct.BankAccountID], err)
	}
}

// Tracker XC-06: the statement's closing balance reaches the column exactly. Through float64 this value became
// 98765432109876.5312.
func TestXC06_AClosingBalanceIsRecordedExactly(t *testing.T) {
	cleanTables(t)
	ctx := context.Background()
	tenant, entity := uuid.NewString(), uuid.NewString()
	acct := newTestAccount(tenant, entity)
	if _, err := createBankAccount(t, testStore, svcmiddleware.WithTenant(ctx, tenant), acct); err != nil {
		t.Fatal(err)
	}
	ib, err := inbox.New(testStore, events.ConsumerName, inbox.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ib.SetRegion("uk")
	c := events.NewBankStatementConsumer(zap.NewNop(), testStore, nil, ib)
	if err := c.Handle(ctx, tr01Event(t, uuid.NewString(), tenant, entity, acct.BankAccountID, "USD", "98765432109876.53", "2026-12-01")); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := testStore.InTx(ctx, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT ledger_balance::text FROM cash_balances WHERE tenant_id = $1 AND bank_account_id::text = $2`, tenant, acct.BankAccountID).Scan(&stored)
	}); err != nil {
		t.Fatal(err)
	}
	if stored != "98765432109876.5300" {
		t.Fatalf("stored %s", stored)
	}
	// a fifth decimal is not rounded into the column: held for repair, nothing stored
	id := uuid.NewString()
	if err := c.Handle(ctx, tr01Event(t, id, tenant, entity, acct.BankAccountID, "USD", "1.00001", "2026-12-02")); err != nil {
		t.Fatal(err)
	}
	if st := tr01InboxState(t, tenant, id); st != inbox.StateQuarantine || tr01Balances(t, tenant, acct.BankAccountID) != 1 {
		t.Fatalf("a balance the column cannot hold: %q, %d balances", st, tr01Balances(t, tenant, acct.BankAccountID))
	}
}
