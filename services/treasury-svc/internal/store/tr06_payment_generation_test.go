//go:build integration

package store_test

// Tracker TR-06 (treasury A24) against real Postgres, through the real
// payment-status consumer: a resubmitted transfer is a new payment
// generation; the next payment waits while the previous one is unresolved
// (ZS-SVC-E-001 §2 invariant 16); BNK-07 reports are applied to the
// generation they are about.

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/domain"
)

func (x *tr05) resubmit(id string) *domain.TreasuryTransfer {
	x.t.Helper()
	tr, err := testStore.ResolveTreasuryTransfer(x.ctx, domain.ResolveTreasuryTransferParams{
		TenantID: x.tenantID, TransferID: id, Resolution: domain.ResolutionResubmit, Note: "retry", ActorPrincipalID: "maker-1",
	})
	if err != nil {
		x.t.Fatal(err)
	}
	return tr
}

func (x *tr05) operatorReturn(id string) {
	x.t.Helper()
	if _, err := testStore.MarkTransferReturned(x.ctx, domain.MarkTransferReturnedParams{
		TenantID: x.tenantID, TransferID: id, Reason: "bank phoned", ActorPrincipalID: "ops-1",
	}); err != nil {
		x.t.Fatal(err)
	}
}

// reportGen delivers a BNK-07 report about one payment generation.
func (x *tr05) reportGen(eventID, id string, gen int, status string) {
	x.t.Helper()
	x.reportAs(eventID, x.tenantID, x.tenantID, domain.TransferSourceReference(id, gen), status, false)
}

func (x *tr05) quarantined(eventID string) bool {
	return x.inboxState(x.tenantID, eventID) == string(inbox.StateQuarantine)
}

// Returned by the bank, resubmitted: generation 2, nothing to wait for;
// it completes on its own payment's settlement, and the first payment's
// settlement arriving afterwards is held for review.
func TestTR06_AResubmissionIsANewPayment(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	x.report(uuid.NewString(), tr.TransferID, "REJECTED", false)
	again := x.resubmit(tr.TransferID)
	if again.PaymentGeneration != 2 || again.PriorPaymentOpen || again.ReturnSource != "" {
		t.Fatalf("resubmitted after the bank's return: %+v", again)
	}
	if _, err := testStore.ApproveTreasuryTransfer(x.ctx, domain.ApproveTreasuryTransferParams{TenantID: x.tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferSubmitted(x.ctx, x.tenantID, tr.TransferID, "attempt-2", "executor-1"); err != nil {
		t.Fatal(err)
	}
	ev := uuid.NewString()
	x.reportGen(ev, tr.TransferID, 1, "SETTLED") // the first payment, late
	if !x.quarantined(ev) {
		t.Fatalf("the replaced payment settled: inbox %q, want quarantine", x.inboxState(x.tenantID, ev))
	}
	if got := x.get(tr.TransferID); got.Status != domain.TransferSubmitted || got.SettledAt != nil {
		t.Fatalf("the replaced payment's settlement moved the transfer: %+v", got)
	}
	x.reportGen(uuid.NewString(), tr.TransferID, 2, "SETTLED")
	if got := x.get(tr.TransferID); got.Status != domain.TransferCompleted {
		t.Fatalf("generation 2 settled: status %s", got.Status)
	}
}

// Returned by an operator: the bank has not said the payment is resolved.
// The resubmission waits until BNK-07 reports it rejected, returned or
// cancelled. A settlement of it means money moved: held for review.
func TestTR06_AfterAnOperatorsReturnTheNextPaymentWaitsForTheBank(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	x.operatorReturn(tr.TransferID)
	if got := x.get(tr.TransferID); got.ReturnSource != domain.ReturnSourceOperator {
		t.Fatalf("operator's return: source %q", got.ReturnSource)
	}
	again := x.resubmit(tr.TransferID)
	if again.PaymentGeneration != 2 || !again.PriorPaymentOpen {
		t.Fatalf("resubmitted after an operator's return: %+v", again)
	}
	x.reportGen(uuid.NewString(), tr.TransferID, 1, "ACCEPTED")
	if got := x.get(tr.TransferID); !got.PriorPaymentOpen {
		t.Fatal("a report that is not final resolved the previous payment")
	}
	x.reportGen(uuid.NewString(), tr.TransferID, 1, "CANCELLED")
	if got := x.get(tr.TransferID); got.PriorPaymentOpen || got.Status != domain.TransferPendingApproval {
		t.Fatalf("the bank cancelled the previous payment: %+v", got)
	}

	y := newTR05(t)
	tr2 := y.submitted(false)
	y.operatorReturn(tr2.TransferID)
	y.resubmit(tr2.TransferID)
	ev := uuid.NewString()
	y.reportGen(ev, tr2.TransferID, 1, "SETTLED")
	if !y.quarantined(ev) {
		t.Fatalf("the operator-returned payment settled: inbox %q, want quarantine", y.inboxState(y.tenantID, ev))
	}
	if got := y.get(tr2.TransferID); !got.PriorPaymentOpen {
		t.Fatal("a settlement resolved the previous payment")
	}
}

// The bank confirming an operator's return before the resubmission means
// the resubmission need not wait; an operator-returned payment reported
// settled before it is held for review.
func TestTR06_TheBankConfirmsAnOperatorsReturn(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	x.operatorReturn(tr.TransferID)
	x.report(uuid.NewString(), tr.TransferID, "RETURNED", false)
	if got := x.get(tr.TransferID); got.ReturnSource != domain.ReturnSourceBank || got.Status != domain.TransferReturned {
		t.Fatalf("bank confirmed the return: %+v", got)
	}
	if again := x.resubmit(tr.TransferID); again.PriorPaymentOpen {
		t.Fatal("waits although the bank resolved the payment")
	}

	y := newTR05(t)
	tr2 := y.submitted(false)
	y.operatorReturn(tr2.TransferID)
	ev := uuid.NewString()
	y.report(ev, tr2.TransferID, "SETTLED", false)
	if !y.quarantined(ev) {
		t.Fatalf("operator-returned payment settled: inbox %q, want quarantine", y.inboxState(y.tenantID, ev))
	}
	if got := y.get(tr2.TransferID); got.Status != domain.TransferReturned || got.SettledAt != nil {
		t.Fatalf("transfer moved: %+v", got)
	}
}

// A report about a generation not issued yet is quarantined.
func TestTR06_AReportAboutAGenerationNotIssuedIsQuarantined(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	ev := uuid.NewString()
	x.reportGen(ev, tr.TransferID, 2, "SETTLED")
	if !x.quarantined(ev) {
		t.Fatalf("generation 2 of a generation-1 transfer: inbox %q", x.inboxState(x.tenantID, ev))
	}
	if got := x.get(tr.TransferID); got.SettledAt != nil {
		t.Fatal("settlement recorded")
	}
}

// The manual return records its actor, not the authorizer.
func TestTR06_TheOperatorsReturnEventNamesTheOperator(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	x.operatorReturn(tr.TransferID)
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1
		AND event_type = 'com.zoikosuite.treasury.treasury-transfer.returned'
		AND convert_from(payload, 'UTF8') LIKE '%"actor_principal":"ops-1"%'
		AND convert_from(payload, 'UTF8') LIKE '%"return_source":"OPERATOR"%'`, tr.TransferID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("returned event with the operator: %d %v", n, err)
	}
}

// Rolling 000018 (and 000017) back refuses while their data exists.
func TestTR06_RollbackRefusesWhileGenerationsExist(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	tr2 := x.submitted(false)
	x.report(uuid.NewString(), tr2.TransferID, "REJECTED", false)
	x.resubmit(tr2.TransferID)
	for _, f := range []string{"000018_transfer_payment_generation.down.sql", "000017_transfer_settlement_evidence.down.sql"} {
		sql, err := os.ReadFile("../../deployments/migrations/" + f)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := testPool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(context.Background(), string(sql))
		_ = tx.Rollback(context.Background())
		if err == nil {
			t.Fatalf("%s ran while its data exists", f)
		}
	}
}
