package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/retention-registry-svc/internal/domain"
	"zoiko.io/retention-registry-svc/internal/store"
)

// Hold lifecycle against real Postgres (migration 000005), as a role that cannot
// bypass RLS. Skipped when TEST_DATABASE_URL is unset.

func newDraft(t *testing.T, s *store.PgStore, tenant, class string) string {
	t.Helper()
	id := uuid.NewString()
	tn := tenant
	cad := 30
	err := s.CreateLegalHold(ctxFor(tenant), &domain.LegalHold{
		LegalHoldID: id, ScopeDescription: "matter", Authority: "Counsel", RecordClass: strp(class),
		TenantID: &tn, HoldStatus: domain.HoldStatusDraft, StartedAt: time.Now().UTC(), CreatedAt: time.Now().UTC(),
		CreatedByPrincipalID: "maker", ReviewCadenceDays: &cad, Revision: 1,
	})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	return id
}

func tr(t *testing.T, s *store.PgStore, tenant, id string, cmd domain.HoldCommand, actor, reason string) (*domain.LegalHold, error) {
	t.Helper()
	return s.TransitionLegalHold(ctxFor(tenant), domain.TransitionInput{ID: id, CallerTenantID: tenant, Command: cmd, Actor: actor, Reason: reason}, "corr-1")
}

func resolveBlocked(t *testing.T, s *store.PgStore, tenant, class string) bool {
	t.Helper()
	tn := tenant
	res, err := s.Resolve(ctxFor(tenant), class, nil, &tn, nil)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	return res.Blocked
}

func TestHoldLifecycle_PG_FullPathAndResolve(t *testing.T) {
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin))
	id := newDraft(t, s, tenantA, "PG_LIFE")

	if resolveBlocked(t, s, tenantA, "PG_LIFE") {
		t.Fatal("a draft must not block")
	}
	if _, err := tr(t, s, tenantA, id, domain.CmdApprove, "approver", ""); !errors.Is(err, domain.ErrHoldWrongState) {
		t.Fatalf("approve before submit: want ErrHoldWrongState, got %v", err)
	}
	if _, err := tr(t, s, tenantA, id, domain.CmdSubmit, "maker", ""); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, err := tr(t, s, tenantA, id, domain.CmdApprove, "maker", ""); !errors.Is(err, domain.ErrHoldSelfDecision) {
		t.Fatalf("self approval: want ErrHoldSelfDecision, got %v", err)
	}
	h, err := tr(t, s, tenantA, id, domain.CmdApprove, "approver", "")
	if err != nil || h.HoldStatus != domain.HoldStatusActive || h.ActivatedAt == nil || h.NextReviewAt == nil {
		t.Fatalf("approve: %+v %v", h, err)
	}
	if !resolveBlocked(t, s, tenantA, "PG_LIFE") {
		t.Fatal("an approved hold must block")
	}
	if _, err := tr(t, s, tenantA, id, domain.CmdVoid, "maker", "oops"); !errors.Is(err, domain.ErrHoldWrongState) {
		t.Fatalf("void of an ACTIVE hold: want ErrHoldWrongState, got %v", err)
	}
	if _, err := tr(t, s, tenantA, id, domain.CmdRequestRelease, "counsel", ""); !errors.Is(err, domain.ErrHoldReasonRequired) {
		t.Fatalf("release request without reason: got %v", err)
	}
	if _, err := tr(t, s, tenantA, id, domain.CmdRequestRelease, "counsel", "settled"); err != nil {
		t.Fatalf("release request: %v", err)
	}
	if !resolveBlocked(t, s, tenantA, "PG_LIFE") {
		t.Fatal("RELEASE_PENDING must still block")
	}
	if _, err := s.ReleaseLegalHold(ctxFor(tenantA), id, tenantA, "counsel", "gc"); !errors.Is(err, domain.ErrHoldSelfDecision) {
		t.Fatalf("requester releasing: want ErrHoldSelfDecision, got %v", err)
	}
	if _, err := s.ReleaseLegalHold(ctxFor(tenantA), id, tenantA, "other", "gc"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if resolveBlocked(t, s, tenantA, "PG_LIFE") {
		t.Fatal("a released hold must not block")
	}

	evs, err := s.ListHoldEvents(ctxFor(tenantA), id, tenantA)
	if err != nil || len(evs) < 5 {
		t.Fatalf("expected the whole history, got %d events, err %v", len(evs), err)
	}
}

func TestHoldLifecycle_PG_StaleRevisionAndVoid(t *testing.T) {
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin))
	id := newDraft(t, s, tenantA, "PG_VOID")
	bad := 9
	_, err := s.TransitionLegalHold(ctxFor(tenantA), domain.TransitionInput{ID: id, CallerTenantID: tenantA, Command: domain.CmdSubmit, Actor: "maker", ExpectedRevision: &bad}, "c")
	if !errors.Is(err, domain.ErrHoldStaleRevision) {
		t.Fatalf("stale revision: got %v", err)
	}
	h, err := tr(t, s, tenantA, id, domain.CmdVoid, "maker", "raised in error")
	if err != nil || h.HoldStatus != domain.HoldStatusVoided {
		t.Fatalf("void: %+v %v", h, err)
	}
}

func TestHoldLifecycle_PG_ReviewChangesDatesOnly(t *testing.T) {
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin))
	id := addHold(t, s, tenantA, "PG_REV", strp(tenantA))
	next := time.Now().UTC().Add(45 * 24 * time.Hour)
	h, err := s.ReviewLegalHold(ctxFor(tenantA), domain.ReviewInput{ID: id, CallerTenantID: tenantA, Actor: "counsel", Outcome: domain.ReviewOutcomeExtend, Note: "ongoing", NextReviewAt: &next}, "c")
	if err != nil {
		t.Fatalf("review: %v", err)
	}
	if h.HoldStatus != domain.HoldStatusActive || h.LastReviewedAt == nil || h.NextReviewAt == nil || h.Revision != 2 {
		t.Fatalf("review should only move dates and bump revision: %+v", h)
	}
	if !resolveBlocked(t, s, tenantA, "PG_REV") {
		t.Fatal("review must not lift protection")
	}
	d := newDraft(t, s, tenantA, "PG_REV2")
	if _, err := s.ReviewLegalHold(ctxFor(tenantA), domain.ReviewInput{ID: d, CallerTenantID: tenantA, Actor: "c", Outcome: domain.ReviewOutcomeConfirm, Note: "n"}, "c"); !errors.Is(err, domain.ErrHoldWrongState) {
		t.Fatalf("review of a draft: got %v", err)
	}
}

func TestHoldLifecycle_PG_TenantIsolationAndSummary(t *testing.T) {
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin))
	idB := newDraft(t, s, tenantB, "PG_ISO")
	if _, err := tr(t, s, tenantA, idB, domain.CmdSubmit, "maker", ""); !errors.Is(err, domain.ErrLegalHoldNotFound) {
		t.Fatalf("another tenant's hold must look absent, got %v", err)
	}
	if _, err := s.ListHoldEvents(ctxFor(tenantA), idB, tenantA); !errors.Is(err, domain.ErrLegalHoldNotFound) {
		t.Fatalf("events of another tenant's hold: got %v", err)
	}
	addHold(t, s, tenantA, "PG_SUM1", strp(tenantA))
	sum, err := s.SummariseHolds(ctxFor(tenantA), tenantA, time.Now().UTC())
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if sum.Draft != 0 || sum.Active < 1 {
		t.Fatalf("tenant A summary must not count tenant B's draft: %+v", sum)
	}
	sumB, _ := s.SummariseHolds(ctxFor(tenantB), tenantB, time.Now().UTC())
	if sumB.Draft != 1 {
		t.Fatalf("tenant B should see its own draft: %+v", sumB)
	}
}

func TestHoldEvents_PG_AppendOnly(t *testing.T) {
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin))
	id := newDraft(t, s, tenantA, "PG_APP")
	app := appRolePool(t, admin)
	ctx := context.Background()
	for _, stmt := range []string{
		"UPDATE hold_events SET event_type='X' WHERE legal_hold_id=$1",
		"DELETE FROM hold_events WHERE legal_hold_id=$1",
	} {
		// Scoped to the tenant so RLS shows the row: without it the statement would
		// match nothing and "succeed" for the wrong reason.
		tx, err := app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantA); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM hold_events WHERE legal_hold_id=$1", id).Scan(&n); err != nil || n == 0 {
			t.Fatalf("precondition: the event must be visible to its tenant (n=%d err=%v)", n, err)
		}
		if _, err := tx.Exec(ctx, stmt, id); err == nil {
			t.Errorf("%q must be refused", stmt)
		}
		_ = tx.Rollback(ctx)
	}
}
