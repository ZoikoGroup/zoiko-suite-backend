//go:build integration

package store_test

// Tracker TR-05 (treasury A23) against real Postgres, through the real
// payment-status consumer and the real inbox. ZS-SVC-E-001 §2 invariant 18:
// "Payment initiation does not equal payment settlement". A transfer is
// COMPLETED only on BNK-07's SETTLED, RETURNED on its rejection, return or
// cancellation, and never moved backwards by a late or repeated report.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/events"
)

type tr05 struct {
	*tr02Fixture
	t *testing.T
	c *events.PaymentStatusConsumer
}

func newTR05(t *testing.T) *tr05 {
	t.Helper()
	f := newTR02Fixture(t, "1000000")
	ib, err := inbox.New(testStore, events.PaymentStatusConsumerName, inbox.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ib.SetRegion("uk")
	c := events.NewPaymentStatusConsumer(zap.NewNop(), testStore, ib)
	c.SetRetryDelay(0)
	return &tr05{tr02Fixture: f, t: t, c: c}
}

// submitted creates, approves and submits a transfer to BNK-06, as Execute
// does; crossEntity flags it cross-entity (the store does not re-derive it).
func (x *tr05) submitted(crossEntity bool) *domain.TreasuryTransfer {
	x.t.Helper()
	x.n++
	tr, _, err := testStore.CreateTreasuryTransfer(x.ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: typeFor(crossEntity),
		ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: x.tenantID, SourceBankAccountID: x.src, TargetBankAccountID: x.tgt, Amount: "100", CurrencyCode: "USD",
		IsCrossEntity: crossEntity, CorrelationID: uuid.NewString(), MakerPrincipalID: "maker-1",
	})
	if err != nil {
		x.t.Fatal(err)
	}
	if _, err := approveTyped(x.ctx, domain.ApproveTreasuryTransferParams{TenantID: x.tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		x.t.Fatal(err)
	}
	if crossEntity {
		if _, err := testStore.AuthorizeTreasuryTransfer(x.ctx, domain.AuthorizeTreasuryTransferParams{TenantID: x.tenantID, TransferID: tr.TransferID, AuthorizerPrincipalID: "authorizer-1"}); err != nil {
			x.t.Fatal(err)
		}
	}
	tr, err = testStore.MarkTransferSubmitted(x.ctx, x.tenantID, tr.TransferID, "attempt-"+tr.TransferID, "executor-1", storeTestRail)
	if err != nil {
		x.t.Fatal(err)
	}
	return tr
}

// completeAfterSettlement records BNK-07 settlement evidence directly and
// completes the transfer: for tests about the lifecycle, not about how
// settlement arrives (the consumer tests below cover that).
func completeAfterSettlement(t *testing.T, ctx context.Context, tenantID, transferID string) (*domain.TreasuryTransfer, error) {
	t.Helper()
	recordSettlement(t, tenantID, transferID)
	return testStore.CompleteSettledTransfer(ctx, tenantID, transferID)
}

// recordSettlement records BNK-07 settlement evidence directly, as the
// payment-status consumer does.
func recordSettlement(t *testing.T, tenantID, transferID string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), `UPDATE treasury_transfers
		SET settled_at = now(), settlement_payment_id = 'pay-test', settlement_finality_source = 'STATEMENT'
		WHERE tenant_id = $1 AND transfer_id = $2`, tenantID, transferID); err != nil {
		t.Fatalf("record settlement: %v", err)
	}
}

// report delivers a BNK-07 payment execution state for a transfer.
func (x *tr05) report(eventID, transferID, status string, conflict bool) {
	x.t.Helper()
	x.reportAs(eventID, x.tenantID, x.tenantID, "treasury-transfer:"+transferID, status, conflict)
}

func (x *tr05) reportAs(eventID, envelopeTenant, payloadTenant, sourceRef, status string, conflict bool) {
	x.t.Helper()
	data, _ := json.Marshal(map[string]any{
		"PaymentID": "pay-" + sourceRef, "TenantID": payloadTenant, "LegalEntityID": "ent", "SourceReference": sourceRef,
		"Status": status, "FinalitySource": "STATEMENT", "HasOpenConflict": conflict, "UpdatedAt": "2026-12-17T10:00:00Z",
	})
	ev, _ := json.Marshal(map[string]any{"id": eventID, "type": "com.zoikosuite.banking.payment-execution-state." + map[string]string{
		"SETTLED": "settled", "RETURNED": "returned", "REJECTED": "rejected", "CANCELLED": "cancelled", "ACCEPTED": "accepted",
	}[status], "tenantid": envelopeTenant, "residencyregion": "uk", "classification": "confidential", "data": json.RawMessage(data)})
	if err := x.c.Handle(context.Background(), ev); err != nil {
		x.t.Fatal(err)
	}
}

func (x *tr05) get(id string) *domain.TreasuryTransfer {
	x.t.Helper()
	tr, err := testStore.GetTreasuryTransfer(x.ctx, x.tenantID, id)
	if err != nil {
		x.t.Fatal(err)
	}
	return tr
}

func (x *tr05) inboxState(tenant, eventID string) string {
	x.t.Helper()
	var st string
	_ = testStore.InTx(context.Background(), tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT state FROM eventing_inbox WHERE tenant_id = $1 AND event_id = $2`, tenant, eventID).Scan(&st)
	})
	return st
}

func (x *tr05) outboxCount(transferID, eventType string) int {
	x.t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = $2`, transferID, eventType).Scan(&n); err != nil {
		x.t.Fatal(err)
	}
	return n
}

// A same-entity transfer stays SUBMITTED until BNK-07 reports it settled;
// a report that is not settlement changes nothing. Settlement completes it
// once, with its evidence, however often it is delivered.
func TestTR05_ATransferCompletesOnSettlementNotSubmission(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	if _, err := testStore.CompleteSettledTransfer(x.ctx, x.tenantID, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	if got := x.get(tr.TransferID); got.Status != domain.TransferSubmitted {
		t.Fatalf("submitted, not settled: status %s", got.Status)
	}
	x.report(uuid.NewString(), tr.TransferID, "ACCEPTED", false)
	if got := x.get(tr.TransferID); got.Status != domain.TransferSubmitted {
		t.Fatalf("accepted is not settled: status %s", got.Status)
	}

	ev := uuid.NewString()
	for i := 0; i < 2; i++ {
		x.report(ev, tr.TransferID, "SETTLED", false)
	}
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false) // a second, distinct settled report
	got := x.get(tr.TransferID)
	if got.Status != domain.TransferCompleted || got.SettledAt == nil || got.SettlementPaymentID == "" || got.SettlementFinalitySource != "STATEMENT" {
		t.Fatalf("settled: %+v", got)
	}
	if !got.SettledAt.Equal(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("settled_at is BNK-07's observation, got %v", got.SettledAt)
	}
	if n := x.outboxCount(tr.TransferID, "com.zoikosuite.treasury.treasury-transfer.settled"); n != 1 {
		t.Fatalf("settled emitted %d times, want once", n)
	}
}

// A cross-entity transfer settled before its ledger and intercompany steps
// finish keeps the evidence and completes when Execute finishes them.
func TestTR05_SettlementBeforeTheLedgerStepsCompletesWhenTheyFinish(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(true)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	got := x.get(tr.TransferID)
	if got.Status != domain.TransferSubmitted || got.SettledAt == nil {
		t.Fatalf("settled mid-saga: status %s settled_at %v, want SUBMITTED with evidence", got.Status, got.SettledAt)
	}
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "journal-1", "executor-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferIntercompanyPaired(x.ctx, x.tenantID, tr.TransferID, "ic-1", "executor-1"); err != nil {
		t.Fatal(err)
	}
	done, err := testStore.CompleteSettledTransfer(x.ctx, x.tenantID, tr.TransferID)
	if err != nil || done.Status != domain.TransferCompleted {
		t.Fatalf("the last step with settlement on file: %v %v", done, err)
	}
}

// Rejected, returned or cancelled by the bank: the transfer is RETURNED
// with the bank's reason, so resolve applies. A late settled report does
// not undo it.
func TestTR05_ABankRefusalReturnsTheTransfer(t *testing.T) {
	for _, status := range []string{"REJECTED", "RETURNED", "CANCELLED"} {
		x := newTR05(t)
		tr := x.submitted(false)
		x.report(uuid.NewString(), tr.TransferID, status, false)
		got := x.get(tr.TransferID)
		if got.Status != domain.TransferReturned || got.ReturnReason == "" {
			t.Fatalf("%s: status %s reason %q, want RETURNED with the bank's reason", status, got.Status, got.ReturnReason)
		}
		x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
		if got := x.get(tr.TransferID); got.Status != domain.TransferReturned || got.SettledAt != nil {
			t.Fatalf("%s then a late settled: status %s settled_at %v", status, got.Status, got.SettledAt)
		}
	}
}

// While provider and bank evidence disagree, nothing is decided.
func TestTR05_AnOpenConflictDecidesNothing(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", true)
	x.report(uuid.NewString(), tr.TransferID, "RETURNED", true)
	if got := x.get(tr.TransferID); got.Status != domain.TransferSubmitted || got.SettledAt != nil {
		t.Fatalf("open conflict: status %s settled_at %v", got.Status, got.SettledAt)
	}
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false) // conflict resolved
	if got := x.get(tr.TransferID); got.Status != domain.TransferCompleted {
		t.Fatalf("resolved as settled: status %s", got.Status)
	}
}

// Reports treasury must not act on are quarantined, with the transfer
// untouched: a settled transfer rejected (a contradiction; its return is
// a linked return, TR-05e), another tenant's payload, an unknown transfer,
// a payment on a transfer not recorded as sent. Another domain's payment
// is ignored.
func TestTR05_UnsafeReportsAreQuarantined(t *testing.T) {
	x := newTR05(t)

	settled := x.submitted(false)
	x.report(uuid.NewString(), settled.TransferID, "SETTLED", false)
	ev := uuid.NewString()
	x.report(ev, settled.TransferID, "REJECTED", false)
	if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateQuarantine) {
		t.Fatalf("a completed transfer reported rejected: inbox %q, want quarantine", st)
	}
	if got := x.get(settled.TransferID); got.Status != domain.TransferCompleted {
		t.Fatalf("completed transfer changed to %s", got.Status)
	}

	open := x.submitted(false)
	ev = uuid.NewString()
	x.reportAs(ev, x.tenantID, uuid.NewString(), "treasury-transfer:"+open.TransferID, "SETTLED", false)
	if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateQuarantine) {
		t.Fatalf("payload of another tenant: inbox %q", st)
	}
	ev = uuid.NewString()
	x.report(ev, uuid.NewString(), "SETTLED", false)
	if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateQuarantine) {
		t.Fatalf("unknown transfer: inbox %q", st)
	}
	if got := x.get(open.TransferID); got.Status != domain.TransferSubmitted || got.SettledAt != nil {
		t.Fatalf("transfer touched by a quarantined report: %+v", got)
	}

	approved, err := x.create("10", false)
	if err != nil {
		t.Fatal(err)
	}
	ev = uuid.NewString()
	x.report(ev, approved.TransferID, "REJECTED", false)
	if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateQuarantine) {
		t.Fatalf("refusal of a payment not recorded as sent: inbox %q", st)
	}

	ev = uuid.NewString()
	x.reportAs(ev, x.tenantID, x.tenantID, "ap-payment:"+open.TransferID, "SETTLED", false)
	if st := x.inboxState(x.tenantID, ev); st != "" {
		t.Fatalf("another domain's payment left an inbox receipt %q", st)
	}
	if got := x.get(open.TransferID); got.Status != domain.TransferSubmitted {
		t.Fatalf("another domain's payment moved the transfer to %s", got.Status)
	}
}

// The database refuses a COMPLETED transfer without settlement evidence,
// whatever path writes it.
func TestTR05_TheDatabaseRefusesCompletionWithoutSettlement(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	_, err := testPool.Exec(context.Background(), `UPDATE treasury_transfers SET status='COMPLETED' WHERE transfer_id=$1`, tr.TransferID)
	if err == nil {
		t.Fatal("a COMPLETED transfer without settled_at was written")
	}
}

// BNK-07 can report settlement before Execute has recorded the transfer
// as submitted: the evidence is kept and the transfer completes when
// Execute records it.
func TestTR05_SettlementReportedBeforeSubmissionIsRecorded(t *testing.T) {
	x := newTR05(t)
	tr, err := x.create("100", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := approveTyped(x.ctx, domain.ApproveTreasuryTransferParams{TenantID: x.tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatal(err)
	}
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	if got := x.get(tr.TransferID); got.Status != domain.TransferApproved || got.SettledAt == nil {
		t.Fatalf("settled before recorded as submitted: status %s settled_at %v", got.Status, got.SettledAt)
	}
	if _, err := testStore.MarkTransferSubmitted(x.ctx, x.tenantID, tr.TransferID, "attempt-1", "executor-1", storeTestRail); err != nil {
		t.Fatal(err)
	}
	done, err := testStore.CompleteSettledTransfer(x.ctx, x.tenantID, tr.TransferID)
	if err != nil || done.Status != domain.TransferCompleted {
		t.Fatalf("recorded as submitted with settlement on file: %v %v", done, err)
	}
}

// A settlement report for a transfer not (or no longer) sent to BNK-06 is
// quarantined: draft, awaiting approval, or resubmitted after a return,
// where the report is the returned payment's.
func TestTR05_SettlementOfATransferNotSentIsQuarantined(t *testing.T) {
	x := newTR05(t)
	pending, err := x.create("100", false)
	if err != nil {
		t.Fatal(err)
	}
	draft, err := x.create("100", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range []*domain.TreasuryTransfer{pending, draft} {
		ev := uuid.NewString()
		x.report(ev, tr.TransferID, "SETTLED", false)
		if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateQuarantine) {
			t.Fatalf("%s: inbox %q, want quarantine", tr.Status, st)
		}
		if got := x.get(tr.TransferID); got.SettledAt != nil {
			t.Fatalf("%s: settlement recorded", tr.Status)
		}
	}
}

// Cross-entity: settled, then returned before its ledger steps finished.
// The return keeps the settlement in treasury_transfer.returned; a
// resubmission clears it, so the returned payment's settlement cannot
// complete the new one, and its late report is quarantined.
func TestTR05_AResubmissionDoesNotInheritTheReturnedPaymentsSettlement(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(true)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	x.report(uuid.NewString(), tr.TransferID, "RETURNED", false)
	if got := x.get(tr.TransferID); got.Status != domain.TransferReturned || got.SettledAt == nil {
		t.Fatalf("settled then returned: status %s settled_at %v", got.Status, got.SettledAt)
	}
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1
		AND event_type = 'com.zoikosuite.treasury.treasury-transfer.returned' AND convert_from(payload, 'UTF8') LIKE '%settlement_payment_id%'`, tr.TransferID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("treasury_transfer.returned carrying the settlement: %d %v", n, err)
	}

	again, err := testStore.ResolveTreasuryTransfer(x.ctx, domain.ResolveTreasuryTransferParams{
		TenantID: x.tenantID, TransferID: tr.TransferID, Resolution: domain.ResolutionResubmit, Note: "retry", ActorPrincipalID: "maker-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.SettledAt != nil || again.SettlementPaymentID != "" || again.SettlementFinalitySource != "" {
		t.Fatalf("resubmitted with the returned payment's settlement: %+v", again)
	}
	ev := uuid.NewString()
	x.report(ev, tr.TransferID, "SETTLED", false)
	if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateQuarantine) {
		t.Fatalf("the returned payment's late settlement: inbox %q, want quarantine", st)
	}
}

// A transfer completed before TR-05 (at submission, no settled_at) is
// kept by the NOT VALID constraint, and a settlement report for it
// changes nothing and does not fail.
func TestTR05_ATransferCompletedBeforeTR05IsLeftAsItIs(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE treasury_transfers DROP CONSTRAINT treasury_transfers_completed_is_settled`,
		`UPDATE treasury_transfers SET status = 'COMPLETED' WHERE transfer_id = '` + tr.TransferID + `'`,
		`ALTER TABLE treasury_transfers ADD CONSTRAINT treasury_transfers_completed_is_settled CHECK (status <> 'COMPLETED' OR settled_at IS NOT NULL) NOT VALID`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	ev := uuid.NewString()
	x.report(ev, tr.TransferID, "SETTLED", false)
	if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateCompleted) {
		t.Fatalf("settled report on a pre-TR-05 completed transfer: inbox %q, want completed", st)
	}
	if got := x.get(tr.TransferID); got.Status != domain.TransferCompleted || got.SettledAt != nil {
		t.Fatalf("pre-TR-05 transfer changed: %+v", got)
	}
}
