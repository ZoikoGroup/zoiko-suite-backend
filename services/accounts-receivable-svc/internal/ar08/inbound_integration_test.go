//go:build integration

package ar08

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/accounts-receivable-svc/internal/kit"
)

type inboundEnv struct {
	t      *testing.T
	h      *Inbound
	tenant string
	entity string
}

func newInboundEnv(t *testing.T) *inboundEnv {
	t.Helper()
	deps := kit.Deps{DB: kit.NewDB(pool), Log: zap.NewNop(), Clock: func() time.Time { return testNow }}
	return &inboundEnv{t: t, h: NewInbound(deps), tenant: uuid.NewString(), entity: uuid.NewString()}
}

type settle struct {
	ID, Key, Txn, Class, Customer, Amount, Currency string
	Identified                                      bool
	EventID                                         string
}

func (e *inboundEnv) newSettle(class string) settle {
	return settle{ID: uuid.NewString(), Key: "BANK:" + uuid.NewString(), Txn: uuid.NewString(), Class: class, Amount: "1250.5000", Currency: "USD", EventID: uuid.NewString()}
}

// confirmedMsg is the CloudEvents wire form banking's outbox publishes (canonical + legacy fields side by side).
func (e *inboundEnv) confirmedMsg(s settle) []byte {
	data := fmt.Sprintf(`{"settlement_id":%q,"settlement_key":%q,"tenant_id":%q,"legal_entity_id":%q,"bank_account_id":%q,"transaction_id":%q,"transaction_version":1,
		"direction":"CREDIT","amount":%s,"currency":%q,"value_date":"2026-10-10","booking_date":"2026-10-10","confirmed_at":"2026-10-10T10:00:00Z",
		"provider_alias":"x","classification":%q,"identified":%t,"customer_reference":%q}`,
		s.ID, s.Key, e.tenant, e.entity, uuid.NewString(), s.Txn, s.Amount, s.Currency, s.Class, s.Identified, s.Customer)
	return []byte(fmt.Sprintf(`{"specversion":"1.0","id":%q,"type":%q,"tenantid":%q,"legalentityid":%q,"correlationid":"c1","data":%s}`,
		s.EventID, EventSettlementConfirmed, e.tenant, e.entity, data))
}

func (e *inboundEnv) reversedMsg(s settle, eventID, reason string) []byte {
	data := fmt.Sprintf(`{"reversal_id":%q,"settlement_id":%q,"settlement_key":%q,"tenant_id":%q,"legal_entity_id":%q,"transaction_id":%q,"amount":%s,"currency":%q,
		"classification":%q,"reason":%q,"evidence_reference":"ev","reversed_at":"2026-10-11T10:00:00Z"}`,
		uuid.NewString(), s.ID, s.Key, e.tenant, e.entity, s.Txn, s.Amount, s.Currency, s.Class, reason)
	return []byte(fmt.Sprintf(`{"specversion":"1.0","id":%q,"type":%q,"tenantid":%q,"data":%s}`, eventID, EventSettlementReversed, e.tenant, data))
}

func (e *inboundEnv) handle(msg []byte) string {
	e.t.Helper()
	out, err := e.h.Handle(context.Background(), msg)
	require.NoError(e.t, err)
	return out
}

func (e *inboundEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	require.NoError(e.t, pool.QueryRow(context.Background(), sql, append([]any{e.tenant}, args...)...).Scan(&n))
	return n
}

func (e *inboundEnv) receipt(txn string) (id, customer string, amount kit.Amount, blocked bool, exception string, version int) {
	e.t.Helper()
	require.NoError(e.t, pool.QueryRow(context.Background(), `SELECT receipt_id::text, COALESCE(customer_party_id::text,''), amount, blocked, COALESCE(control_exception,''), version
		FROM ar08_receipts WHERE tenant_id = $1 AND bank_transaction_id = $2`, e.tenant, txn).Scan(&id, &customer, &amount, &blocked, &exception, &version))
	return
}

func (e *inboundEnv) receiptsFor(txn string) int {
	return e.count(`SELECT count(*) FROM ar08_receipts WHERE tenant_id = $1 AND bank_transaction_id = $2`, txn)
}

func TestInbound_ConfirmedCustomerReceiptCreatesOneReceiptOnce(t *testing.T) {
	e := newInboundEnv(t)
	party := uuid.NewString()
	s := e.newSettle("CUSTOMER_RECEIPT")
	s.Identified, s.Customer = true, party
	msg := e.confirmedMsg(s)

	require.Equal(t, OutReceipted, e.handle(msg))
	_, customer, amount, blocked, _, _ := e.receipt(s.Txn)
	require.Equal(t, party, customer)
	require.Equal(t, kit.MustAmount("1250.5"), amount, "the exact settled amount")
	require.False(t, blocked)
	require.Zero(t, e.count(`SELECT count(*) FROM ar08_unidentified_cash WHERE tenant_id = $1`), "an identified receipt needs no triage")
	require.Zero(t, e.count(`SELECT count(*) FROM ar08_applications WHERE tenant_id = $1`), "receipt is not application")

	// at-least-once delivery: same event again, and the same fact under a new event id
	require.Equal(t, OutDuplicate, e.handle(msg))
	s2 := s
	s2.EventID = uuid.NewString()
	require.Equal(t, OutNoop, e.handle(e.confirmedMsg(s2)))
	require.Equal(t, 1, e.receiptsFor(s.Txn))
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_inbound_settlements WHERE tenant_id = $1`))
}

func TestInbound_UnidentifiedCashIsTriagedNeverGivenACustomer(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT") // Identified=false
	require.Equal(t, OutReceipted, e.handle(e.confirmedMsg(s)))
	_, customer, _, _, _, _ := e.receipt(s.Txn)
	require.Empty(t, customer)
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_unidentified_cash WHERE tenant_id = $1 AND status = 'OPEN'`))

	// Banking says "identified" but the reference is not a party id AR can use: still no guessed customer.
	s2 := e.newSettle("CUSTOMER_RECEIPT")
	s2.Identified, s2.Customer = true, "ACME LTD INV-77"
	require.Equal(t, OutReceipted, e.handle(e.confirmedMsg(s2)))
	_, customer, _, _, _, _ = e.receipt(s2.Txn)
	require.Empty(t, customer)
	require.Equal(t, 2, e.count(`SELECT count(*) FROM ar08_unidentified_cash WHERE tenant_id = $1`))
}

func TestInbound_OnlyCustomerReceiptsBecomeReceipts(t *testing.T) {
	e := newInboundEnv(t)
	for _, class := range []string{"TRANSFER", "FINANCING", "INTEREST", "REFUND", "OTHER"} {
		s := e.newSettle(class)
		require.Equal(t, OutNotARCash, e.handle(e.confirmedMsg(s)), class)
		require.Zero(t, e.receiptsFor(s.Txn), class)
	}
	require.Equal(t, 5, e.count(`SELECT count(*) FROM ar08_inbound_settlements WHERE tenant_id = $1 AND state = 'NOT_AR_CASH'`))
}

func TestInbound_LinksAnExistingReceiptInsteadOfCreatingASecond(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT")
	party := uuid.NewString()
	s.Identified, s.Customer = true, party
	_, err := pool.Exec(context.Background(), `INSERT INTO ar08_receipts (receipt_id, tenant_id, legal_entity_id, bank_transaction_id, settlement_ref, customer_party_id, currency, amount,
		applied_amount, unapplied_amount, difference_amount, value_date, registered_by) VALUES ($1,$2,$3,$4,'MANUAL',$5,'USD','1250.5',0,'1250.5',0,'2026-10-10','clerk')`,
		uuid.NewString(), e.tenant, e.entity, s.Txn, party)
	require.NoError(t, err)

	require.Equal(t, OutLinked, e.handle(e.confirmedMsg(s)))
	require.Equal(t, 1, e.receiptsFor(s.Txn))
	_, _, _, blocked, _, _ := e.receipt(s.Txn)
	require.False(t, blocked, "an agreeing receipt is not disturbed")

	// A pre-registered receipt that disagrees with Banking's confirmed settlement is blocked, not trusted.
	m := e.newSettle("CUSTOMER_RECEIPT")
	m.Identified, m.Customer = true, party
	_, err = pool.Exec(context.Background(), `INSERT INTO ar08_receipts (receipt_id, tenant_id, legal_entity_id, bank_transaction_id, settlement_ref, customer_party_id, currency, amount,
		applied_amount, unapplied_amount, difference_amount, value_date, registered_by) VALUES ($1,$2,$3,$4,'MANUAL',$5,'USD','999',0,'999',0,'2026-10-10','clerk')`,
		uuid.NewString(), e.tenant, e.entity, m.Txn, party)
	require.NoError(t, err)
	require.Equal(t, OutLinked, e.handle(e.confirmedMsg(m)))
	_, _, _, blocked, exc, _ := e.receipt(m.Txn)
	require.True(t, blocked)
	require.Contains(t, exc, "SETTLEMENT_MISMATCH")
}

func TestInbound_ReversalBlocksTheReceiptAndKeepsIt(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT")
	require.Equal(t, OutReceipted, e.handle(e.confirmedMsg(s)))
	_, _, _, _, _, v0 := e.receipt(s.Txn)

	rev := e.reversedMsg(s, uuid.NewString(), "returned by the bank")
	require.Equal(t, OutReversed, e.handle(rev))
	id, _, _, blocked, exc, v1 := e.receipt(s.Txn)
	require.True(t, blocked)
	require.Contains(t, exc, "SETTLEMENT_REVERSED")
	require.Equal(t, v0+1, v1)
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_unidentified_cash WHERE tenant_id = $1 AND receipt_id = $2 AND status = 'REVERSED'`, id), "its triage is closed")
	require.Equal(t, 1, e.receiptsFor(s.Txn), "never deleted")

	require.Equal(t, OutDuplicate, e.handle(rev), "redelivered")
	require.Equal(t, OutNoop, e.handle(e.reversedMsg(s, uuid.NewString(), "again")), "a second reversal event is a no-op")
	_, _, _, _, _, v2 := e.receipt(s.Txn)
	require.Equal(t, v1, v2, "the receipt is not touched twice")
	// a late redelivery of the confirmation does not revive it
	require.Equal(t, OutDuplicate, e.handle(e.confirmedMsg(s)))
	require.Equal(t, OutNoop, e.handle(e.confirmedMsg(func() settle { x := s; x.EventID = uuid.NewString(); return x }())))
	_, _, _, blocked, _, _ = e.receipt(s.Txn)
	require.True(t, blocked)
}

func TestInbound_ReversalOfAppliedCashRaisesAControlException(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT")
	require.Equal(t, OutReceipted, e.handle(e.confirmedMsg(s)))
	_, err := pool.Exec(context.Background(), `UPDATE ar08_receipts SET applied_amount = amount, unapplied_amount = 0, state = 'FULLY_APPLIED' WHERE tenant_id = $1 AND bank_transaction_id = $2`, e.tenant, s.Txn)
	require.NoError(t, err)

	require.Equal(t, OutReversedApplied, e.handle(e.reversedMsg(s, uuid.NewString(), "chargeback")))
	_, _, _, blocked, exc, _ := e.receipt(s.Txn)
	require.True(t, blocked)
	require.Contains(t, exc, "APPLIED_RECEIPT_REVERSED")
	var state string
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT state FROM ar08_receipts WHERE tenant_id = $1 AND bank_transaction_id = $2`, e.tenant, s.Txn).Scan(&state))
	require.Equal(t, "FULLY_APPLIED", state, "AR does not silently unwind an application")
}

func TestInbound_ReversalBeforeConfirmationCreatesNoReceipt(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT")
	require.Equal(t, OutReversalFirst, e.handle(e.reversedMsg(s, uuid.NewString(), "overtook")))
	require.Equal(t, OutReversedBefore, e.handle(e.confirmedMsg(s)))
	require.Zero(t, e.receiptsFor(s.Txn), "cash Banking already reversed never becomes a receipt")
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_inbound_settlements WHERE tenant_id = $1 AND state = 'REVERSED'`))
}

func TestInbound_ASecondSettlementForTheSameFactCreatesNothing(t *testing.T) {
	e := newInboundEnv(t)
	a := e.newSettle("CUSTOMER_RECEIPT")
	require.Equal(t, OutReceipted, e.handle(e.confirmedMsg(a)))
	dupKey := e.newSettle("CUSTOMER_RECEIPT")
	dupKey.Key = a.Key // same business key, different settlement and transaction
	require.Equal(t, OutConflict, e.handle(e.confirmedMsg(dupKey)))
	dupTxn := e.newSettle("CUSTOMER_RECEIPT")
	dupTxn.Txn = a.Txn // same bank transaction, different settlement
	require.Equal(t, OutConflict, e.handle(e.confirmedMsg(dupTxn)))
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_receipts WHERE tenant_id = $1`))
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_inbound_settlements WHERE tenant_id = $1`))
	require.Equal(t, 2, e.count(`SELECT count(*) FROM ar08_inbound_inbox WHERE tenant_id = $1 AND outcome = 'CONFLICT'`), "the conflict is visible")
}

func TestInbound_MalformedAndForeignMessages(t *testing.T) {
	e := newInboundEnv(t)
	good := e.newSettle("CUSTOMER_RECEIPT")
	base := string(e.confirmedMsg(good))
	mutate := func(from, to string) []byte {
		out := []byte(replaceOnce(t, base, from, to))
		return out
	}
	for name, msg := range map[string][]byte{
		"not json":          []byte("{"),
		"no event id":       mutate(`"id":"`+good.EventID+`"`, `"id":""`),
		"debit":             mutate(`"direction":"CREDIT"`, `"direction":"DEBIT"`),
		"negative amount":   mutate(`"amount":1250.5000`, `"amount":-1250.5`),
		"zero amount":       mutate(`"amount":1250.5000`, `"amount":0`),
		"too many decimals": mutate(`"amount":1250.5000`, `"amount":1.00001`),
		"unknown class":     mutate(`"classification":"CUSTOMER_RECEIPT"`, `"classification":"GIFT"`),
		"bad currency":      mutate(`"currency":"USD"`, `"currency":"US"`),
		"tenant mismatch":   mutate(`"tenant_id":"`+e.tenant+`","legal_entity_id"`, `"tenant_id":"`+uuid.NewString()+`","legal_entity_id"`),
		"bad settlement id": mutate(`"settlement_id":"`+good.ID+`"`, `"settlement_id":"nope"`),
	} {
		out, err := e.h.Handle(context.Background(), msg)
		require.ErrorIs(t, err, ErrMalformedInbound, name)
		require.Equal(t, OutMalformed, out, name)
	}
	require.Zero(t, e.count(`SELECT count(*) FROM ar08_receipts WHERE tenant_id = $1`))
	// another service's event on a shared topic is ignored, not an error
	out, err := e.h.Handle(context.Background(), []byte(`{"id":"x","type":"com.zoikosuite.banking.statement.accepted","tenantid":"`+e.tenant+`","data":{}}`))
	require.NoError(t, err)
	require.Equal(t, OutIgnoredType, out)
}

func replaceOnce(t *testing.T, s, from, to string) string {
	t.Helper()
	i := indexOf(s, from)
	require.GreaterOrEqual(t, i, 0, "mutation anchor %q missing", from)
	return s[:i] + to + s[i+len(from):]
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestInbound_LegacyEnvelopeShapeIsAccepted(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT")
	var canon map[string]any
	require.NoError(t, json.Unmarshal(e.confirmedMsg(s), &canon))
	legacy := map[string]any{"event_id": s.EventID, "event_type": EventSettlementConfirmedLegacy, "tenant_id": e.tenant, "payload": canon["data"]}
	b, _ := json.Marshal(legacy)
	require.Equal(t, OutReceipted, e.handle(b))
}

func TestInbound_ConcurrentDeliveryCreatesOneReceipt(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT")
	same := e.confirmedMsg(s)
	outs := make(chan string, 16)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			msg := same
			if i%2 == 1 { // same settlement under a different event id
				x := s
				x.EventID = uuid.NewString()
				msg = e.confirmedMsg(x)
			}
			out, err := e.h.Handle(context.Background(), msg)
			if err != nil { // a lost race on a unique key is transient: the redelivery must then see the committed row
				out, err = e.h.Handle(context.Background(), msg)
			}
			require.NoError(t, err)
			outs <- out
		}(i)
	}
	wg.Wait()
	close(outs)
	created := 0
	for o := range outs {
		if o == OutReceipted {
			created++
		}
	}
	require.Equal(t, 1, created)
	require.Equal(t, 1, e.receiptsFor(s.Txn))
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_unidentified_cash WHERE tenant_id = $1`))
}

func TestInbound_TenantsAreIsolated(t *testing.T) {
	a, b := newInboundEnv(t), newInboundEnv(t)
	s := a.newSettle("CUSTOMER_RECEIPT")
	require.Equal(t, OutReceipted, a.handle(a.confirmedMsg(s)))
	// the other tenant reusing the same ids/keys is its own fact
	require.Equal(t, OutReceipted, b.handle(b.confirmedMsg(s)))
	require.Equal(t, 1, a.receiptsFor(s.Txn))
	require.Equal(t, 1, b.receiptsFor(s.Txn))
	// a reversal in tenant B does not touch tenant A
	require.Equal(t, OutReversed, b.handle(b.reversedMsg(s, uuid.NewString(), "b only")))
	_, _, _, blockedA, _, _ := a.receipt(s.Txn)
	require.False(t, blockedA)
}

func TestInbound_SettlementRecordGuards(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT")
	require.Equal(t, OutReceipted, e.handle(e.confirmedMsg(s)))
	ctx := context.Background()
	_, err := pool.Exec(ctx, `UPDATE ar08_inbound_settlements SET amount = 1 WHERE tenant_id = $1 AND settlement_id = $2`, e.tenant, s.ID)
	require.ErrorContains(t, err, "AR08_INBOUND_IMMUTABLE")
	_, err = pool.Exec(ctx, `DELETE FROM ar08_inbound_settlements WHERE tenant_id = $1 AND settlement_id = $2`, e.tenant, s.ID)
	require.ErrorContains(t, err, "AR08_INBOUND_NOT_DELETABLE")
	require.Equal(t, OutReversed, e.handle(e.reversedMsg(s, uuid.NewString(), "r")))
	_, err = pool.Exec(ctx, `UPDATE ar08_inbound_settlements SET state = 'RECEIPTED' WHERE tenant_id = $1 AND settlement_id = $2`, e.tenant, s.ID)
	require.ErrorContains(t, err, "AR08_INBOUND_REVERSED")
}

func TestInbound_ParkedMessageIsReplayedOnce(t *testing.T) {
	e := newInboundEnv(t)
	s := e.newSettle("CUSTOMER_RECEIPT")
	msg := kafka.Message{Topic: "t-" + uuid.NewString(), Partition: 0, Offset: 7, Value: e.confirmedMsg(s)}
	out, ok := e.h.park(context.Background(), msg, "transient failure persisted: db down", maxInboundAttempts)
	require.True(t, ok)
	require.Equal(t, "DEAD_LETTERED", out)
	// parking the same offset again is idempotent
	_, ok = e.h.park(context.Background(), msg, "again", maxInboundAttempts)
	require.True(t, ok)
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM ar08_inbound_dead_letters WHERE topic = $1`, msg.Topic).Scan(&n))
	require.Equal(t, 1, n)

	// a malformed message stays parked on replay (it can never succeed)
	bad := kafka.Message{Topic: msg.Topic, Partition: 0, Offset: 8, Value: []byte("{")}
	_, ok = e.h.park(context.Background(), bad, "not json", 1)
	require.True(t, ok)

	replayed, err := e.h.ReplayDeadLetters(context.Background())
	require.NoError(t, err)
	require.GreaterOrEqual(t, replayed, 1)
	require.Equal(t, 1, e.receiptsFor(s.Txn))
	var status string
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT status FROM ar08_inbound_dead_letters WHERE topic = $1 AND offset_no = 8`, msg.Topic).Scan(&status))
	require.Equal(t, "OPEN", status)
	// replaying again changes nothing
	_, err = e.h.ReplayDeadLetters(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, e.receiptsFor(s.Txn))
}

// The cross-service handoff, from Banking's side of the wire: the banking-connector contract examples (checked by banking's own test
// against what its outbox really writes) are fed to this consumer unchanged except for fresh ids. If Banking changes the shape of
// the event, its test fails until the example is updated, and this test then shows whether AR still understands it.
func TestInbound_BankingContractExamplesAreUnderstood(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "banking-connector-svc", "contracts", "events", "examples", name))
		require.NoError(t, err, "the banking contract example must exist")
		return string(b)
	}
	e := newInboundEnv(t)
	ids := map[string]string{ // the examples' fixed ids -> fresh ones, so runs never collide
		"11111111-1111-4111-8111-111111111111": e.tenant, "22222222-2222-4222-8222-222222222222": e.entity,
		"33333333-3333-4333-8333-333333333333": uuid.NewString(), "44444444-4444-4444-8444-444444444444": uuid.NewString(),
		"55555555-5555-4555-8555-555555555555": uuid.NewString(), "66666666-6666-4666-8666-666666666666": uuid.NewString(),
		"88888888-8888-4888-8888-888888888888": uuid.NewString(), "77777777-7777-4777-8777-777777777777": uuid.NewString(),
	}
	fresh := func(s string) []byte {
		for from, to := range ids {
			s = strings.ReplaceAll(s, from, to)
		}
		return []byte(s)
	}
	confirmed, reversed := fresh(read("inbound-settlement.confirmed.example.json")), fresh(read("inbound-settlement.reversed.example.json"))

	require.Equal(t, OutReceipted, e.handle(confirmed), "the real confirmed event creates the receipt")
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_receipts WHERE tenant_id = $1`))
	var amount, currency string
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT amount::text, currency FROM ar08_receipts WHERE tenant_id = $1`, e.tenant).Scan(&amount, &currency))
	require.Equal(t, "250.5000", amount, "the exact settled amount survives the bare-number wire form")
	require.Equal(t, "USD", currency)
	require.Equal(t, 1, e.count(`SELECT count(*) FROM ar08_unidentified_cash WHERE tenant_id = $1 AND status = 'OPEN'`), "the example's reference is not a party id: unidentified, never guessed")

	require.Equal(t, OutDuplicate, e.handle(confirmed), "redelivery")
	require.Equal(t, OutReversed, e.handle(reversed), "the real reversed event blocks the receipt")
	var blocked bool
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT blocked FROM ar08_receipts WHERE tenant_id = $1`, e.tenant).Scan(&blocked))
	require.True(t, blocked)
}
