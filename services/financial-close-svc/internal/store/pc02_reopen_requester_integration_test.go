//go:build integration

// Real-Postgres test for tracker PC-02 (SPEC_DEVIATIONS A6, ACC-14): the reclose certifier must also differ from
// whoever requested the reopen it closes. GetCurrentReopenRequester is the store primitive: the requester of the
// reopen behind the period's latest move into AUTHORIZED_REOPEN, or "" when that is not on record.
package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

func pc02Close(t *testing.T, ctx context.Context, s *store.PgStore, id, from, to, principal string, clearReopen bool) {
	t.Helper()
	now := time.Now().UTC()
	doc := "doc-" + uuid.NewString()
	if _, err := s.ApplyPeriodTransition(ctx, id, []string{from}, domain.PeriodUpdate{
		To: to, PrincipalID: principal, At: now, LockedAt: &now, EvidenceDocID: &doc, ClearReopen: clearReopen,
	}, "", "", "corr-"+uuid.NewString(), principal); err != nil {
		t.Fatalf("%s -> %s: %v", from, to, err)
	}
}

func pc02Reopen(t *testing.T, ctx context.Context, s *store.PgStore, id, requester, approver string) {
	t.Helper()
	now := time.Now().UTC()
	req := &domain.ReopenRequest{
		RequestID: uuid.NewString(), FiscalPeriodID: id, RequestedByPrincipalID: requester, Reason: "misposting found",
		ReopenUntil: now.Add(48 * time.Hour), Status: domain.ReopenPending, CreatedAt: now,
	}
	if err := s.CreateReopenRequest(ctx, req, "corr-"+uuid.NewString(), requester); err != nil {
		t.Fatalf("reopen request: %v", err)
	}
	if _, _, err := s.ApproveReopenRequest(ctx, req.RequestID, approver, "approved", now, "corr-"+uuid.NewString(), approver); err != nil {
		t.Fatalf("approve reopen: %v", err)
	}
}

func TestPgStore_GetCurrentReopenRequester_RealDB(t *testing.T) {
	pool, s, ctx, _ := newHardeningStore(t)
	fp := openFiscalPeriod(t, ctx, s, "pc02 reopen requester")
	id := fp.FiscalPeriodID

	requester := func() string {
		t.Helper()
		got, err := s.GetCurrentReopenRequester(ctx, id)
		if err != nil {
			t.Fatalf("GetCurrentReopenRequester: %v", err)
		}
		return got
	}

	if got := requester(); got != "" {
		t.Fatalf("never reopened: want no requester, got %q", got)
	}

	now := time.Now().UTC()
	if _, _, err := s.StartSoftCloseTransition(ctx, id, domain.PeriodUpdate{PrincipalID: "accountant-1", At: now},
		"soft-closed", "period.soft_closed", "corr-1", "accountant-1", uuid.NewString(), testRequestHash); err != nil {
		t.Fatalf("soft-close: %v", err)
	}
	if _, _, err := s.EnterCloseReviewTransition(ctx, id, domain.PeriodUpdate{PrincipalID: "accountant-1", At: now},
		"close-review-started", "period.close_review_started", "corr-2", "accountant-1", uuid.NewString(), testRequestHash); err != nil {
		t.Fatalf("close-review: %v", err)
	}
	pc02Close(t, ctx, s, id, domain.PeriodCloseReview, domain.PeriodHardClosed, "controller-1", false)
	if got := requester(); got != "" {
		t.Fatalf("hard closed, not reopened: want no requester, got %q", got)
	}

	pc02Reopen(t, ctx, s, id, "accountant-1", "controller-2")
	if got := requester(); got != "accountant-1" {
		t.Fatalf("first reopen: requester = %q, want accountant-1 (not the approver)", got)
	}

	// Another tenant sees nothing of this period.
	other := svcmiddleware.WithTenant(context.Background(), uuid.NewString())
	if got, err := s.GetCurrentReopenRequester(other, id); err != nil || got != "" {
		t.Fatalf("another tenant: got %q, %v; want nothing", got, err)
	}

	// A second reopen answers its own requester, not the first one's.
	pc02Close(t, ctx, s, id, domain.PeriodAuthorizedReopen, domain.PeriodReclosed, "controller-3", true)
	pc02Reopen(t, ctx, s, id, "accountant-2", "controller-3")
	if got := requester(); got != "accountant-2" {
		t.Fatalf("second reopen: requester = %q, want accountant-2", got)
	}

	// A move into AUTHORIZED_REOPEN on record without its request (written around the store): the latest one decides,
	// and it names no requester, so the caller refuses the reclose.
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO period_state_transitions (transition_id, tenant_id, fiscal_period_id, from_state, to_state, principal_id, occurred_at)
		SELECT $1, tenant_id, fiscal_period_id, 'RECLOSED', 'AUTHORIZED_REOPEN', 'someone', now() + interval '1 minute'
		  FROM fiscal_periods WHERE fiscal_period_id = $2`, uuid.NewString(), id); err != nil {
		t.Fatalf("seed unlinked transition: %v", err)
	}
	if got := requester(); got != "" {
		t.Fatalf("latest reopen not linked to a request: want no requester, got %q", got)
	}
}
