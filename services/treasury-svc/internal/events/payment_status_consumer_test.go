package events_test

// PaymentStatusConsumer (tracker TR-05) dispatch, decoding and guard rules
// without a database or broker, with the same fake inbox as the
// BankStatementConsumer tests. The state changes themselves are proved
// against Postgres in internal/store/tr05_settlement_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/events"
)

type fakeFinalityWriter struct {
	applied []domain.PaymentFinality
	err     error
}

func (f *fakeFinalityWriter) ApplyPaymentFinalityInTx(_ context.Context, _ pgx.Tx, _ string, p domain.PaymentFinality) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.applied = append(f.applied, p)
	return "ok", nil
}

func newPaymentStatusConsumer(w *fakeFinalityWriter, proc *fakeProcessor) *events.PaymentStatusConsumer {
	c := events.NewPaymentStatusConsumer(zap.NewNop(), w, proc)
	c.SetRetryDelay(0)
	return c
}

// paymentEvent is a BNK-07 event; data overrides the state's fields
// (a nil value removes the field).
func paymentEvent(t *testing.T, eventID, eventType string, data map[string]any) []byte {
	t.Helper()
	state := map[string]any{
		"PaymentID": "pay-1", "TenantID": "tenant-a", "LegalEntityID": "entity-a",
		"SourceReference": "treasury-transfer:tr-1", "Status": "SETTLED", "FinalitySource": "STATEMENT",
		"HasOpenConflict": false, "UpdatedAt": "2026-12-17T10:00:00Z",
	}
	for k, v := range data {
		if v == nil {
			delete(state, k)
		} else {
			state[k] = v
		}
	}
	raw, err := json.Marshal(map[string]any{
		"id": eventID, "type": eventType, "tenantid": "tenant-a",
		"residencyregion": "uk", "classification": "confidential", "data": state,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

const settledType = "com.zoikosuite.banking.payment-execution-state.settled"

func TestPaymentStatusConsumer_HandsTheTransfersStateToTheStore(t *testing.T) {
	w, proc := &fakeFinalityWriter{}, newFakeProcessor(3)
	c := newPaymentStatusConsumer(w, proc)
	for _, typ := range []string{settledType, "PAYMENT_SETTLED", "com.zoikosuite.banking.payment-execution-state.conflict-resolved"} {
		if err := c.Handle(context.Background(), paymentEvent(t, "ev-"+typ, typ, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.applied) != 3 {
		t.Fatalf("canonical, legacy and conflict-resolved events applied %d times, want 3", len(w.applied))
	}
	f := w.applied[0]
	if f.TransferID != "tr-1" || f.Generation != 1 || f.PaymentID != "pay-1" || f.Status != domain.PaymentSettled || f.FinalitySource != "STATEMENT" || f.ObservedAt.IsZero() {
		t.Fatalf("finality passed to the store: %+v", f)
	}
}

func TestPaymentStatusConsumer_DuplicateDeliveryAppliesOnce(t *testing.T) {
	w, proc := &fakeFinalityWriter{}, newFakeProcessor(3)
	c := newPaymentStatusConsumer(w, proc)
	ev := paymentEvent(t, "ev-1", settledType, nil)
	for i := 0; i < 3; i++ {
		if err := c.Handle(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.applied) != 1 {
		t.Fatalf("applied %d times, want once", len(w.applied))
	}
}

// Other events, and other domains' payments, are not treasury's: no
// inbox receipt, no effect.
func TestPaymentStatusConsumer_IgnoresWhatIsNotATreasuryTransfersPayment(t *testing.T) {
	w, proc := &fakeFinalityWriter{}, newFakeProcessor(3)
	c := newPaymentStatusConsumer(w, proc)
	cases := map[string][]byte{
		"other event type":    paymentEvent(t, "ev-a", "com.zoikosuite.banking.bank-statement.accepted", nil),
		"AP payment":          paymentEvent(t, "ev-b", settledType, map[string]any{"SourceReference": "ap-payment:inv-9"}),
		"no reference":        paymentEvent(t, "ev-c", settledType, map[string]any{"SourceReference": nil}),
		"prefix not at start": paymentEvent(t, "ev-d", settledType, map[string]any{"SourceReference": "x-treasury-transfer:tr-1"}),
		"not json":            []byte("{"),
	}
	for name, ev := range cases {
		if err := c.Handle(context.Background(), ev); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(w.applied) != 0 || len(proc.attempts) != 0 {
		t.Fatalf("applied %d, inbox receipts %d, want none", len(w.applied), len(proc.attempts))
	}
}

// Reports treasury cannot act on safely are quarantined at once, without
// reaching the store or retrying.
func TestPaymentStatusConsumer_QuarantinesUnsafeReports(t *testing.T) {
	cases := map[string]map[string]any{
		"payload of another tenant": {"TenantID": "tenant-b"},
		"payload without a tenant":  {"TenantID": nil},
		"no payment id":             {"PaymentID": ""},
		"empty transfer reference":  {"SourceReference": "treasury-transfer:"},
		"settled without a time":    {"UpdatedAt": nil},
		"payload is not a state":    {"HasOpenConflict": "yes"},
	}
	for name, data := range cases {
		w, proc := &fakeFinalityWriter{}, newFakeProcessor(3)
		c := newPaymentStatusConsumer(w, proc)
		if err := c.Handle(context.Background(), paymentEvent(t, "ev-1", settledType, data)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(w.applied) != 0 || proc.state["ev-1"] != inbox.StateQuarantine || proc.attempts["ev-1"] != 1 {
			t.Fatalf("%s: applied %d, inbox %q after %d attempts, want quarantined at once", name, len(w.applied), proc.state["ev-1"], proc.attempts["ev-1"])
		}
	}
}

// A return with no time is still a return: only settlement needs a time.
func TestPaymentStatusConsumer_AReturnNeedsNoSettlementTime(t *testing.T) {
	w, proc := &fakeFinalityWriter{}, newFakeProcessor(3)
	c := newPaymentStatusConsumer(w, proc)
	ev := paymentEvent(t, "ev-1", "com.zoikosuite.banking.payment-execution-state.returned", map[string]any{"Status": "RETURNED", "UpdatedAt": nil})
	if err := c.Handle(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if len(w.applied) != 1 {
		t.Fatalf("return applied %d times, want once", len(w.applied))
	}
}

func TestPaymentStatusConsumer_StoreRefusalsQuarantineAndOutagesRetry(t *testing.T) {
	for _, err := range []error{domain.ErrTransferNotFound, domain.ErrSettledTransferReversed, domain.ErrReturnedPaymentSettled, domain.ErrInvalidTransferTransition} {
		proc := newFakeProcessor(3)
		c := newPaymentStatusConsumer(&fakeFinalityWriter{err: err}, proc)
		if hErr := c.Handle(context.Background(), paymentEvent(t, "ev-1", settledType, nil)); hErr != nil {
			t.Fatal(hErr)
		}
		if proc.state["ev-1"] != inbox.StateQuarantine || proc.attempts["ev-1"] != 1 {
			t.Fatalf("%v: inbox %q after %d attempts, want quarantined at once", err, proc.state["ev-1"], proc.attempts["ev-1"])
		}
	}

	proc := newFakeProcessor(3)
	c := newPaymentStatusConsumer(&fakeFinalityWriter{err: errors.New("connection reset")}, proc)
	if err := c.Handle(context.Background(), paymentEvent(t, "ev-1", settledType, nil)); err != nil {
		t.Fatal(err)
	}
	if proc.attempts["ev-1"] != 3 || proc.state["ev-1"] != inbox.StateQuarantine {
		t.Fatalf("outage: %d attempts, inbox %q, want the retry budget then quarantine", proc.attempts["ev-1"], proc.state["ev-1"])
	}
}

// Tracker TR-06: a resubmission's payment reports its generation; a
// malformed generation is not a treasury payment the store can place.
func TestPaymentStatusConsumer_PassesThePaymentGeneration(t *testing.T) {
	w, proc := &fakeFinalityWriter{}, newFakeProcessor(3)
	c := newPaymentStatusConsumer(w, proc)
	if err := c.Handle(context.Background(), paymentEvent(t, "ev-1", settledType, map[string]any{"SourceReference": "treasury-transfer:tr-1:3"})); err != nil {
		t.Fatal(err)
	}
	if len(w.applied) != 1 || w.applied[0].TransferID != "tr-1" || w.applied[0].Generation != 3 {
		t.Fatalf("applied %+v", w.applied)
	}
	for _, ref := range []string{"treasury-transfer:tr-1:1", "treasury-transfer:tr-1:x", "treasury-transfer::2"} {
		w, proc := &fakeFinalityWriter{}, newFakeProcessor(3)
		c := newPaymentStatusConsumer(w, proc)
		if err := c.Handle(context.Background(), paymentEvent(t, "ev-1", settledType, map[string]any{"SourceReference": ref})); err != nil {
			t.Fatal(err)
		}
		if len(w.applied) != 0 || proc.state["ev-1"] != inbox.StateQuarantine {
			t.Fatalf("%s: applied %d, inbox %q", ref, len(w.applied), proc.state["ev-1"])
		}
	}
}
