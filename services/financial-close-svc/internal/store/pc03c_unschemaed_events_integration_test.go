//go:build integration

// Tracker PC-03c: period.reopen-rejected and financial-snapshot.integrity-failed were emitted, but no real-Postgres
// test ever emitted them, so the outbox contract check never noticed they had no schema. These tests emit both
// through the store with the check on (pc03aStore), so a payload that drifts from its schema, or a schema that goes
// missing again, fails the suite.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
)

func TestPC03c_ReopenRejectionPublishesOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	fp := openFiscalPeriod(t, ctx, s, "pc03c reopen rejected")
	id := fp.FiscalPeriodID
	now := time.Now().UTC()
	if _, _, err := s.StartSoftCloseTransition(ctx, id, domain.PeriodUpdate{PrincipalID: "accountant-1", At: now},
		"soft-closed", "period.soft_closed", "corr-1", "accountant-1", uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnterCloseReviewTransition(ctx, id, domain.PeriodUpdate{PrincipalID: "accountant-1", At: now},
		"close-review-started", "period.close_review_started", "corr-2", "accountant-1", uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	pc02Close(t, ctx, s, id, domain.PeriodCloseReview, domain.PeriodHardClosed, "controller-1", false)

	req := &domain.ReopenRequest{
		RequestID: uuid.NewString(), FiscalPeriodID: id, RequestedByPrincipalID: "requester-1", Reason: "late invoice",
		ReopenUntil: now.Add(48 * time.Hour), Status: domain.ReopenPending, CreatedAt: now,
	}
	if err := s.CreateReopenRequest(ctx, req, "corr-req", "requester-1"); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3`,
			tenantID, id, "com.zoikosuite.accounting.period.reopen-rejected").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// The requester cannot reject their own request, and a refusal publishes nothing.
	if _, err := s.RejectReopenRequest(ctx, req.RequestID, "requester-1", "no", now, "corr-self", "requester-1"); !errors.Is(err, domain.ErrReopenSelfApproval) {
		t.Fatalf("self-rejection: %v", err)
	}
	if n := count(); n != 0 {
		t.Fatalf("a refused rejection published %d events", n)
	}

	got, err := s.RejectReopenRequest(ctx, req.RequestID, "cfo-1", "not material", now, "corr-reject", "cfo-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.ReopenRejected || got.DecidedByPrincipalID != "cfo-1" {
		t.Fatalf("rejected request: %+v", got)
	}
	// Rejecting it again finds no pending request; still one event.
	if _, err := s.RejectReopenRequest(ctx, req.RequestID, "cfo-1", "not material", now, "corr-reject", "cfo-1"); !errors.Is(err, domain.ErrReopenRequestNotFound) {
		t.Fatalf("second rejection: %v", err)
	}
	if n := count(); n != 1 {
		t.Fatalf("reopen-rejected: %d events, want 1", n)
	}
	var state string
	if err := pool.QueryRow(context.Background(), `SELECT close_status FROM fiscal_periods WHERE fiscal_period_id = $1`, id).Scan(&state); err != nil || state != domain.PeriodHardClosed {
		t.Fatalf("a rejected reopen left the period %s (%v)", state, err)
	}
}

func TestPC03c_SnapshotIntegrityFailurePublishesWithoutASignature(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	snapshotID := uuid.NewString()
	if err := s.RecordSnapshotIntegrityFailure(ctx, &domain.SnapshotIntegrityFailure{
		SnapshotID: snapshotID, LegalEntityID: "le-1", Purpose: "STATUTORY", SnapshotStatus: "SEALED",
		StoredContentHash: "aaa", RecomputedHash: "bbb", HashMatched: false, SignatureMatched: false, CheckedAt: time.Now().UTC(),
	}, "corr-verify", "auditor-1"); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := pool.QueryRow(context.Background(), `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3`,
		tenantID, snapshotID, "com.zoikosuite.accounting.financial-snapshot.integrity-failed").Scan(&raw); err != nil {
		t.Fatalf("integrity-failed event: %v", err)
	}
	env := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatal(err)
	}
	data := env["data"].(map[string]any)
	if data["checked_by"] != "auditor-1" || data["hash_matched"] != false || data["recomputed_hash"] != "bbb" {
		t.Fatalf("integrity-failed data: %v", data)
	}
	for k := range data {
		if k == "signature" || k == "recomputed_signature" || k == "content_signature" {
			t.Fatalf("the event carries a signature field %q: it would be a valid signature over tampered content", k)
		}
	}
}
