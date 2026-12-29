package paymentinit_test

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/paymentinit"
)

// subjectPayload is a BNK-06 (B13) outcome payload carrying the full payment subject.
func subjectPayload() map[string]any {
	return map[string]any{
		"source_reference": "src-1", "provider_ref": "prov-1", "attempt_id": "att-1",
		"amount": "15.0000", "currency": "GBP", "payer_account_ref": "acct-1", "end_to_end_id": "e2e-1",
	}
}

// A submitted event keeps its subject and still moves the status.
func TestHandle_Submitted_RecordsSubjectAndMovesStatus(t *testing.T) {
	store := newFakeStore(&fakeRow{tenantID: "t1", sourceReference: "src-1", status: domain.StatusPrepared})
	h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())
	out, err := h.Handle(context.Background(), event(t, "ev-1", "PAYMENT_SUBMITTED", "t1", subjectPayload()))
	if err != nil || out != paymentinit.OutcomeSubmitted {
		t.Fatalf("outcome = %s %v", out, err)
	}
	if len(store.subjects) != 1 {
		t.Fatalf("subjects = %d, want 1", len(store.subjects))
	}
	got := store.subjects[0]
	want := domain.AttemptSubject{
		TenantID: "t1", AttemptID: "att-1", LegalEntityID: "le-1", SourceReference: "src-1", EndToEndID: "e2e-1",
		ProviderRef: "prov-1", Amount: "15.0000", Currency: "GBP", PayerAccountRef: "acct-1",
	}
	if got != want {
		t.Fatalf("subject = %+v\nwant      %+v", got, want)
	}
}

// A rejection changes no status but its subject is kept, so a statement debit for it is a conflict.
func TestHandle_Rejected_KeepsSubjectOnly(t *testing.T) {
	store := newFakeStore(&fakeRow{tenantID: "t1", sourceReference: "src-1", status: domain.StatusPrepared})
	h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())
	out, err := h.Handle(context.Background(), event(t, "ev-1", "PAYMENT_SUBMISSION_REJECTED", "t1", subjectPayload()))
	if err != nil || out != paymentinit.OutcomeSubjectOnly {
		t.Fatalf("outcome = %s %v", out, err)
	}
	if len(store.subjects) != 1 || store.calls != 0 {
		t.Fatalf("subjects = %d, status calls = %d; want 1 and 0", len(store.subjects), store.calls)
	}
	if store.rows["t1\x00src-1"].status != domain.StatusPrepared {
		t.Fatalf("a rejection must not move the status, got %s", store.rows["t1\x00src-1"].status)
	}
}

// A rejection whose subject this service refuses is malformed, not silently "kept".
func TestHandle_Rejected_RefusedSubjectIsMalformed(t *testing.T) {
	store := newFakeStore()
	store.subjectErr = domain.ErrInvalidSubject
	h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())
	out, err := h.Handle(context.Background(), event(t, "ev-1", "PAYMENT_SUBMISSION_REJECTED", "t1", subjectPayload()))
	if err != nil || out != paymentinit.OutcomeMalformed {
		t.Fatalf("outcome = %s %v", out, err)
	}
}

// A refused subject on a submitted event does not block the status change.
func TestHandle_Submitted_RefusedSubjectStillMovesStatus(t *testing.T) {
	store := newFakeStore(&fakeRow{tenantID: "t1", sourceReference: "src-1", status: domain.StatusPrepared})
	store.subjectErr = domain.ErrInvalidSubject
	h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())
	out, err := h.Handle(context.Background(), event(t, "ev-1", "PAYMENT_SUBMITTED", "t1", subjectPayload()))
	if err != nil || out != paymentinit.OutcomeSubmitted {
		t.Fatalf("outcome = %s %v", out, err)
	}
}

// An outage while keeping the subject is retried before anything else happens.
func TestHandle_SubjectOutage_IsTransient(t *testing.T) {
	store := newFakeStore(&fakeRow{tenantID: "t1", sourceReference: "src-1", status: domain.StatusPrepared})
	store.subjectErr = domain.ErrStoreUnavailable
	h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())
	_, err := h.Handle(context.Background(), event(t, "ev-1", "PAYMENT_SUBMITTED", "t1", subjectPayload()))
	if err == nil || !paymentinit.IsTransient(err) {
		t.Fatalf("expected a transient error, got %v", err)
	}
	if store.calls != 0 {
		t.Fatalf("the status must wait for the subject, got %d status calls", store.calls)
	}
}

// An incomplete subject (no reference to match a statement by, or a pre-B13 field set) is not kept.
func TestHandle_IncompleteSubject_NotRecorded(t *testing.T) {
	for _, drop := range []string{"attempt_id", "amount", "currency", "payer_account_ref"} {
		store := newFakeStore(&fakeRow{tenantID: "t1", sourceReference: "src-1", status: domain.StatusPrepared})
		h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())
		p := subjectPayload()
		delete(p, drop)
		if out, err := h.Handle(context.Background(), event(t, "ev-1", "PAYMENT_SUBMITTED", "t1", p)); err != nil || out != paymentinit.OutcomeSubmitted {
			t.Fatalf("without %s: outcome = %s %v", drop, out, err)
		}
		if len(store.subjects) != 0 {
			t.Errorf("without %s the subject must not be kept", drop)
		}
	}
	// Both references missing: nothing to match a statement line by.
	store := newFakeStore()
	h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())
	p := subjectPayload()
	delete(p, "provider_ref")
	delete(p, "end_to_end_id")
	if out, _ := h.Handle(context.Background(), event(t, "ev-1", "PAYMENT_SUBMISSION_REJECTED", "t1", p)); out != paymentinit.OutcomeIgnored || len(store.subjects) != 0 {
		t.Fatalf("no references: outcome = %s, subjects = %d", out, len(store.subjects))
	}
	// One reference is enough.
	store = newFakeStore()
	h = paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())
	p = subjectPayload()
	delete(p, "provider_ref")
	if out, _ := h.Handle(context.Background(), event(t, "ev-1", "PAYMENT_SUBMISSION_REJECTED", "t1", p)); out != paymentinit.OutcomeSubjectOnly {
		t.Fatalf("end-to-end id only: outcome = %s", out)
	}
}
