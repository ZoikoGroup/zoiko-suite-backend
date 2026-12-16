// Package events_test covers BankStatementConsumer's dispatch, decoding and
// delivery-guarantee rules without a database or broker — mirrors
// bank-reconciliation-svc's own ConflictConsumer test shape exactly: a fake
// Processor reproduces the inbox's observable contract (one effect per
// event id, retry budget then quarantine, poison quarantines at once).
package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/events"
)

type fakeBalanceWriter struct {
	written []domain.CashBalance
	// accounts are the tenant's BNK-01 accounts by id; nil means the default account acct-1 (tenant-a, entity-a, USD)
	accounts map[string]*domain.BankAccount
	readErr  error
}

func (f *fakeBalanceWriter) BankAccountInTx(_ context.Context, _ pgx.Tx, tenantID, id string) (*domain.BankAccount, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	accts := f.accounts
	if accts == nil {
		accts = map[string]*domain.BankAccount{"acct-1": {BankAccountID: "acct-1", TenantID: "tenant-a", LegalEntityID: "entity-a", CurrencyCode: "USD"}}
	}
	a := accts[id]
	if a == nil || a.TenantID != tenantID {
		return nil, nil
	}
	return a, nil
}

func (f *fakeBalanceWriter) CreateCashBalanceInTx(_ context.Context, _ pgx.Tx, bal *domain.CashBalance) error {
	f.written = append(f.written, *bal)
	return nil
}

type fakeRecalculator struct {
	calls int
	err   error
}

func (f *fakeRecalculator) RecalculateAndPublishCashPosition(_ context.Context, _, _, _, _, _ string) (*domain.CashPositionSnapshot, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &domain.CashPositionSnapshot{SnapshotID: "snap-1"}, nil
}

// fakeProcessor reproduces the inbox's observable contract.
type fakeProcessor struct {
	maxAttempts int
	state       map[string]string
	attempts    map[string]int
	down        error
}

func newFakeProcessor(max int) *fakeProcessor {
	return &fakeProcessor{maxAttempts: max, state: map[string]string{}, attempts: map[string]int{}}
}

func (p *fakeProcessor) Process(ctx context.Context, msg inbox.Message, fn inbox.Handler) (inbox.Result, error) {
	if p.down != nil {
		return inbox.Result{}, p.down
	}
	switch p.state[msg.EventID] {
	case inbox.StateCompleted:
		return inbox.Result{Outcome: inbox.Duplicate}, nil
	case inbox.StateQuarantine:
		return inbox.Result{Outcome: inbox.Held}, nil
	}
	p.attempts[msg.EventID]++
	ref, err := fn(ctx, nil, inbox.Receipt{EventID: msg.EventID, TenantID: msg.TenantID, Attempt: p.attempts[msg.EventID]})
	if err == nil {
		p.state[msg.EventID] = inbox.StateCompleted
		return inbox.Result{Outcome: inbox.Processed, ResultRef: ref, Attempt: p.attempts[msg.EventID]}, nil
	}
	st := inbox.StateFailed
	if errors.Is(err, inbox.ErrPoison) || p.attempts[msg.EventID] >= p.maxAttempts {
		st = inbox.StateQuarantine
	}
	p.state[msg.EventID] = st
	return inbox.Result{FailureState: st, Attempt: p.attempts[msg.EventID]}, err
}

func newConsumer(balances *fakeBalanceWriter, recalc *fakeRecalculator, proc *fakeProcessor) *events.BankStatementConsumer {
	c := events.NewBankStatementConsumer(zap.NewNop(), balances, recalc, proc)
	c.SetRetryDelay(0)
	return c
}

func acceptedEvent(t *testing.T, eventID, tenantID string, payload map[string]interface{}) []byte {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	env := map[string]interface{}{
		"id":            eventID,
		"type":          "com.zoikosuite.banking.bank-statement.accepted",
		"event_id":      eventID,
		"event_type":    "banking.statement.accepted",
		"tenantid":      tenantID,
		"correlationid": "corr-1",
		"data":          json.RawMessage(data),
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return b
}

var okPayload = map[string]interface{}{
	"statement_id":    "stmt-1",
	"connection_id":   "conn-1",
	"tenant_id":       "tenant-a",
	"legal_entity_id": "entity-a",
	"bank_account_id": "acct-1",
	"closing_balance": 12345.67,
	"opening_balance": 10000.00,
	"currency":        "USD",
	"statement_date":  "2026-11-01T00:00:00Z",
	"accepted_at":     "2026-11-19T00:00:00Z",
}

func TestBankStatementConsumer_Handle_WritesRealBalance(t *testing.T) {
	balances := &fakeBalanceWriter{}
	recalc := &fakeRecalculator{}
	proc := newFakeProcessor(3)
	if err := newConsumer(balances, recalc, proc).Handle(context.Background(), acceptedEvent(t, "evt-1", "tenant-a", okPayload)); err != nil {
		t.Fatal(err)
	}
	if len(balances.written) != 1 {
		t.Fatalf("expected exactly 1 cash balance written, got %d", len(balances.written))
	}
	bal := balances.written[0]
	if bal.BankAccountID != "acct-1" || bal.TenantID != "tenant-a" {
		t.Errorf("bank_account_id/tenant_id: %s %s", bal.BankAccountID, bal.TenantID)
	}
	if bal.LedgerBalance != "12345.67" || bal.AvailableBalance != "12345.67" {
		t.Errorf("expected the real closing balance, got ledger=%s available=%s", bal.LedgerBalance, bal.AvailableBalance)
	}
	wantAsOf, _ := time.Parse(time.RFC3339, "2026-11-01T00:00:00Z")
	if !bal.AsOfTimestamp.Equal(wantAsOf) {
		t.Errorf("as_of_timestamp must be the statement's own date, not time.Now(): got %v want %v", bal.AsOfTimestamp, wantAsOf)
	}
	if recalc.calls != 1 {
		t.Errorf("expected recalculation to be attempted once, got %d", recalc.calls)
	}
}

func TestBankStatementConsumer_Handle_DuplicateDeliveryWritesOnce(t *testing.T) {
	balances := &fakeBalanceWriter{}
	recalc := &fakeRecalculator{}
	proc := newFakeProcessor(3)
	c := newConsumer(balances, recalc, proc)
	ev := acceptedEvent(t, "evt-dup", "tenant-a", okPayload)
	if err := c.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if err := c.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if len(balances.written) != 1 {
		t.Fatalf("redelivery must not write twice, got %d writes", len(balances.written))
	}
	if recalc.calls != 1 {
		t.Errorf("redelivery must not recalculate twice, got %d", recalc.calls)
	}
}

func TestBankStatementConsumer_Handle_IgnoresUnrelatedEventType(t *testing.T) {
	balances := &fakeBalanceWriter{}
	recalc := &fakeRecalculator{}
	proc := newFakeProcessor(3)
	ev := map[string]interface{}{
		"id": "evt-x", "type": "com.zoikosuite.banking.bank-statement.quarantined",
		"tenantid": "tenant-a", "data": json.RawMessage(`{}`),
	}
	b, _ := json.Marshal(ev)
	if err := newConsumer(balances, recalc, proc).Handle(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	if len(balances.written) != 0 || recalc.calls != 0 {
		t.Fatalf("an unrelated event type must not be acted on")
	}
}

func TestBankStatementConsumer_Handle_RecalculationFailureDoesNotFailDelivery(t *testing.T) {
	balances := &fakeBalanceWriter{}
	recalc := &fakeRecalculator{err: errors.New("accounts-payable-svc unreachable")}
	proc := newFakeProcessor(3)
	if err := newConsumer(balances, recalc, proc).Handle(context.Background(), acceptedEvent(t, "evt-2", "tenant-a", okPayload)); err != nil {
		t.Fatal(err)
	}
	if len(balances.written) != 1 {
		t.Fatalf("the real balance must still be written even when recalculation fails, got %d", len(balances.written))
	}
}

// Tracker TR-01: a connection need not be linked to a BNK-01 account (BNK-02). Its accepted statement is not a treasury
// balance: processed with nothing recorded and no recalculation, not quarantined as if it needed repair.
func TestBankStatementConsumer_Handle_StatementWithNoBankAccountRecordsNothing(t *testing.T) {
	balances := &fakeBalanceWriter{}
	recalc := &fakeRecalculator{}
	proc := newFakeProcessor(3)
	noAccount := map[string]interface{}{"tenant_id": "tenant-a", "statement_id": "stmt-2", "connection_id": "conn-9", "currency": "USD", "closing_balance": 5}
	if err := newConsumer(balances, recalc, proc).Handle(context.Background(), acceptedEvent(t, "evt-3", "tenant-a", noAccount)); err != nil {
		t.Fatal(err)
	}
	if len(balances.written) != 0 || recalc.calls != 0 {
		t.Fatalf("nothing recorded, nothing recalculated: %d written, %d recalcs", len(balances.written), recalc.calls)
	}
	if proc.state["evt-3"] != inbox.StateCompleted {
		t.Errorf("processed, not held for repair: %q", proc.state["evt-3"])
	}
}

// Tracker TR-01: a statement becomes a bank account's balance only if it is that account's. Otherwise it is quarantined
// for repair and nothing is written: a balance in another currency would be summed into the position as the account's
// own, one under another entity would move that entity's cash.
func TestBankStatementConsumer_Handle_AStatementThatIsNotTheAccountsIsQuarantined(t *testing.T) {
	with := func(k string, v interface{}) map[string]interface{} {
		p := map[string]interface{}{}
		for kk, vv := range okPayload {
			p[kk] = vv
		}
		p[k] = v
		return p
	}
	for name, c := range map[string]struct {
		payload map[string]interface{}
		tenant  string
	}{
		"another currency":         {with("currency", "EUR"), "tenant-a"},
		"another legal entity":     {with("legal_entity_id", "entity-b"), "tenant-a"},
		"an unregistered account":  {with("bank_account_id", "acct-unknown"), "tenant-a"},
		"another tenant's payload": {with("tenant_id", "tenant-b"), "tenant-a"},
		"no tenant in the payload": {with("tenant_id", ""), "tenant-a"},
	} {
		balances := &fakeBalanceWriter{}
		recalc := &fakeRecalculator{}
		proc := newFakeProcessor(3)
		if err := newConsumer(balances, recalc, proc).Handle(context.Background(), acceptedEvent(t, "evt-q", c.tenant, c.payload)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(balances.written) != 0 || recalc.calls != 0 {
			t.Errorf("%s: written %d, recalculated %d", name, len(balances.written), recalc.calls)
		}
		if proc.state["evt-q"] != inbox.StateQuarantine || proc.attempts["evt-q"] != 1 {
			t.Errorf("%s: quarantined at once, got %q after %d attempts", name, proc.state["evt-q"], proc.attempts["evt-q"])
		}
	}
	// a payload naming another tenant's real account, delivered under this tenant, is refused before any read decides it
	other := with("tenant_id", "tenant-b")
	other["bank_account_id"] = "acct-b"
	balances := &fakeBalanceWriter{accounts: map[string]*domain.BankAccount{
		"acct-b": {BankAccountID: "acct-b", TenantID: "tenant-b", LegalEntityID: "entity-a", CurrencyCode: "USD"}}}
	proc := newFakeProcessor(3)
	if err := newConsumer(balances, &fakeRecalculator{}, proc).Handle(context.Background(), acceptedEvent(t, "evt-x", "tenant-a", other)); err != nil {
		t.Fatal(err)
	}
	if len(balances.written) != 0 || proc.state["evt-x"] != inbox.StateQuarantine {
		t.Fatalf("another tenant's account under this tenant's event: written %d, %q", len(balances.written), proc.state["evt-x"])
	}
	// the currency code is compared as a code, not as a spelling
	balances = &fakeBalanceWriter{}
	proc = newFakeProcessor(3)
	if err := newConsumer(balances, &fakeRecalculator{}, proc).Handle(context.Background(), acceptedEvent(t, "evt-l", "tenant-a", with("currency", "usd"))); err != nil || len(balances.written) != 1 {
		t.Fatalf("usd is USD: %v %d", err, len(balances.written))
	}
	// a store that cannot be read is a retryable failure, not a verdict on the statement
	balances = &fakeBalanceWriter{readErr: errors.New("db down")}
	proc = newFakeProcessor(2)
	_ = newConsumer(balances, &fakeRecalculator{}, proc).Handle(context.Background(), acceptedEvent(t, "evt-d", "tenant-a", okPayload))
	if proc.attempts["evt-d"] != 2 || len(balances.written) != 0 {
		t.Fatalf("retried until the budget ran out: %d attempts", proc.attempts["evt-d"])
	}
}

// Tracker XC-06. banking-connector-svc sends the closing balance as an exact decimal (XC-04). This consumer read it as a
// float64 and wrote fmt "%.4f" of it: 98,765,432,109,876.53 became ...876.5312. A balance with a fifth decimal was
// rounded by the NUMERIC(20,4) column, a statement without a closing balance was recorded as a zero balance, and a
// payload whose amount was not a number was dropped without a trace. Now the balance is read exactly and recorded
// exactly, or the event is quarantined for repair.
func TestBankStatementConsumer_Handle_TheClosingBalanceIsRecordedExactlyOrNotAtAll(t *testing.T) {
	with := func(v interface{}) map[string]interface{} {
		p := map[string]interface{}{}
		for k, vv := range okPayload {
			p[k] = vv
		}
		if v == nil {
			delete(p, "closing_balance")
		} else {
			p["closing_balance"] = v
		}
		return p
	}
	for name, c := range map[string]struct {
		amount interface{}
		want   string
	}{
		"beyond float64's digits": {json.Number("98765432109876.53"), "98765432109876.53"},
		"overdrawn":               {json.Number("-0.0001"), "-0.0001"},
		"as a string":             {"250.10", "250.1"},
		"trailing zeros":          {json.Number("7.50000000"), "7.5"},
	} {
		balances := &fakeBalanceWriter{}
		proc := newFakeProcessor(3)
		if err := newConsumer(balances, &fakeRecalculator{}, proc).Handle(context.Background(), acceptedEvent(t, "evt-ok", "tenant-a", with(c.amount))); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(balances.written) != 1 || string(balances.written[0].LedgerBalance) != c.want || string(balances.written[0].AvailableBalance) != c.want {
			t.Errorf("%s: recorded %+v, want %s", name, balances.written, c.want)
		}
	}
	for name, amount := range map[string]interface{}{
		"a fifth decimal":      json.Number("100.00001"),
		"past NUMERIC(20,4)":   json.Number("10000000000000000"),
		"no closing balance":   nil,
		"null closing balance": json.RawMessage("null"),
		"not a number":         "twelve",
		"a fraction":           "1/3",
	} {
		balances := &fakeBalanceWriter{}
		recalc := &fakeRecalculator{}
		proc := newFakeProcessor(3)
		if err := newConsumer(balances, recalc, proc).Handle(context.Background(), acceptedEvent(t, "evt-bad", "tenant-a", with(amount))); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(balances.written) != 0 || recalc.calls != 0 {
			t.Errorf("%s: nothing may be recorded, got %+v", name, balances.written)
		}
		if proc.state["evt-bad"] != inbox.StateQuarantine {
			t.Errorf("%s: held for repair, not dropped: %q", name, proc.state["evt-bad"])
		}
	}
}
