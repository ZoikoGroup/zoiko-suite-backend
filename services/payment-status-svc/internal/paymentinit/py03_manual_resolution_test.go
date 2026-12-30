package paymentinit_test

// Tracker PY-03, integration with payment-initiation-adapter-svc (BNK-06). The fixtures in testdata/ are the exact
// bytes BNK-06's outbox recorded (and its relay publishes) when an operator resolved an ambiguous attempt by hand,
// captured from BNK-06's store integration test (re-captured 2026-12-19 for the two-person review, CTO directive P1):
// the full envelope, legacy and canonical fields, with "resolution": "MANUAL", "evidence_ref" and the review fields
// ("resolution_proposal_id", "resolution_digest", "proposed_by_principal_id", "confirmed_by_principal_id"; the actor
// is the confirming reviewer) in the payload. This consumer must handle them as it handles a provider-reported outcome.

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/paymentinit"
)

type py03Fixture struct {
	raw             []byte
	tenantID        string
	legalEntityID   string
	sourceReference string
	attemptID       string
}

func loadPY03Fixture(t *testing.T, name string) py03Fixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		TenantID      string `json:"tenant_id"`
		LegalEntityID string `json:"legal_entity_id"`
		Payload       struct {
			SourceReference string `json:"source_reference"`
			AttemptID       string `json:"attempt_id"`
			Resolution      string `json:"resolution"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.Payload.Resolution != "MANUAL" || env.TenantID == "" || env.Payload.SourceReference == "" {
		t.Fatalf("fixture %s is not a BNK-06 manual resolution: %s", name, raw)
	}
	return py03Fixture{raw: raw, tenantID: env.TenantID, legalEntityID: env.LegalEntityID,
		sourceReference: env.Payload.SourceReference, attemptID: env.Payload.AttemptID}
}

// A payment BNK-06 reported as ambiguous (PENDING_UNKNOWN here) and an operator then resolved as submitted moves to
// SUBMITTED, with the provider reference the operator recorded; a redelivery changes nothing.
func TestPY03_ManualSubmittedFromBNK06MovesPendingUnknownToSubmitted(t *testing.T) {
	f := loadPY03Fixture(t, "bnk06_manual_submitted.json")
	store := newFakeStore(&fakeRow{tenantID: f.tenantID, sourceReference: f.sourceReference, status: domain.StatusPendingUnknown})
	h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())

	out, err := h.Handle(context.Background(), f.raw)
	if err != nil || out != paymentinit.OutcomeSubmitted {
		t.Fatalf("outcome = %s %v, want %s", out, err, paymentinit.OutcomeSubmitted)
	}
	if got := store.rows[f.tenantID+"\x00"+f.sourceReference].status; got != domain.StatusSubmitted {
		t.Fatalf("status = %s, want SUBMITTED", got)
	}
	if len(store.subjects) != 1 {
		t.Fatalf("subjects = %d, want 1", len(store.subjects))
	}
	sub := store.subjects[0]
	if sub.ProviderRef != "PRV-123" || sub.AttemptID != f.attemptID || sub.LegalEntityID != f.legalEntityID || sub.Amount != "10.5000" {
		t.Fatalf("subject = %+v", sub)
	}

	// At-least-once delivery: the same message again is a no-op, not a second transition.
	out, err = h.Handle(context.Background(), f.raw)
	if err != nil || out != paymentinit.OutcomeNoop {
		t.Fatalf("redelivery: outcome = %s %v, want %s", out, err, paymentinit.OutcomeNoop)
	}
}

// A manual rejection keeps the subject and moves no status: this service's existing rule for BNK-06 rejections. The
// payment therefore stays PENDING_UNKNOWN here until someone cancels it (tracker PY-03b).
func TestPY03_ManualRejectedFromBNK06KeepsTheSubjectOnly(t *testing.T) {
	f := loadPY03Fixture(t, "bnk06_manual_rejected.json")
	store := newFakeStore(&fakeRow{tenantID: f.tenantID, sourceReference: f.sourceReference, status: domain.StatusPendingUnknown})
	h := paymentinit.NewHandler(store, paymentinit.IsTransient, zap.NewNop())

	out, err := h.Handle(context.Background(), f.raw)
	if err != nil || out != paymentinit.OutcomeSubjectOnly {
		t.Fatalf("outcome = %s %v, want %s", out, err, paymentinit.OutcomeSubjectOnly)
	}
	if got := store.rows[f.tenantID+"\x00"+f.sourceReference].status; got != domain.StatusPendingUnknown {
		t.Fatalf("status = %s, want it left PENDING_UNKNOWN", got)
	}
	if len(store.subjects) != 1 || store.subjects[0].AttemptID != f.attemptID {
		t.Fatalf("subjects = %+v", store.subjects)
	}
}
