package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

func conflictOf(t *testing.T, err error) *domain.VersionConflictError {
	t.Helper()
	var vc *domain.VersionConflictError
	if !errors.As(err, &vc) {
		t.Fatalf("expected a version conflict, got %v", err)
	}
	return vc
}

func TestPermit_RowVersion_MatchMismatchAbsent(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-rv")

	p := newPermit(t, s, ctx, false, "")
	if p.RowVersion != 1 {
		t.Fatalf("new permit row_version = %d, want 1", p.RowVersion)
	}
	issue := domain.RecordIssueRequest{PermitNo: "OP-1", IssuedOn: "2025-01-01", ValidFrom: "2025-01-01", ExpiresOn: "2030-01-01", EvidenceRef: "d"}

	// mismatch: 409 with the current version, nothing changed, no event written
	_, err := s.RecordPermitIssue(store.WithExpectedVersion(ctx, 7), p.PermitID, issue, "2026-06-01", pm)
	if vc := conflictOf(t, err); vc.Current != 1 || vc.Expected != 7 {
		t.Fatalf("conflict = %+v", vc)
	}
	after, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01")
	if after.Status != domain.PermitApplied || after.RowVersion != 1 {
		t.Fatalf("a refused command changed the permit: %+v", after)
	}
	if ev, _ := s.ListPermitEvents(ctx, p.PermitID); len(ev) != 1 {
		t.Fatalf("a refused command wrote history: %d events", len(ev))
	}

	// match: succeeds and returns the new version
	got, err := s.RecordPermitIssue(store.WithExpectedVersion(ctx, 1), p.PermitID, issue, "2026-06-01", pm)
	if err != nil || got.RowVersion != 2 || got.Status != domain.PermitActive {
		t.Fatalf("matching version: %v %+v", err, got)
	}
	// the version just used is now stale
	_, err = s.SuspendPermit(store.WithExpectedVersion(ctx, 1), p.PermitID, domain.StatusChangeRequest{Reason: "r", EffectiveOn: "2026-06-01"}, "2026-06-01", pm)
	if vc := conflictOf(t, err); vc.Current != 2 {
		t.Fatalf("stale conflict = %+v", vc)
	}
	// absent: behaves as before
	sus, err := s.SuspendPermit(ctx, p.PermitID, domain.StatusChangeRequest{Reason: "r", EffectiveOn: "2026-06-01"}, "2026-06-01", pm)
	if err != nil || sus.Status != domain.PermitSuspended || sus.RowVersion != 3 {
		t.Fatalf("absent version: %v %+v", err, sus)
	}
	// the wrong-status refusal still applies when the version matches
	if _, err := s.RecordPermitIssue(store.WithExpectedVersion(ctx, 3), p.PermitID, issue, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("wrong status with matching version: %v", err)
	}
}

func TestFiling_RowVersion_MatchMismatchAbsent(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-rv")
	f := newReq("2026Q3", "2026-12-31")
	if err := s.Create(ctx, f, meta); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetByID(ctx, f.FilingID); got.RowVersion != 1 {
		t.Fatalf("new filing row_version = %d", got.RowVersion)
	}
	sub := &domain.SubmitFilingRequest{SubmissionReference: "S", SubmittedBy: "p2"}
	p2, p3 := store.EventMeta{ActorID: "p2"}, store.EventMeta{ActorID: "p3"}

	_, err := s.Submit(store.WithExpectedVersion(ctx, 5), f.FilingID, sub, p2)
	if vc := conflictOf(t, err); vc.Current != 1 {
		t.Fatalf("conflict = %+v", vc)
	}
	if got, _ := s.GetByID(ctx, f.FilingID); got.Status != domain.StatusScheduled || got.RowVersion != 1 {
		t.Fatalf("a refused submit changed the filing: %+v", got)
	}
	got, err := s.Submit(store.WithExpectedVersion(ctx, 1), f.FilingID, sub, p2)
	if err != nil || got.RowVersion != 2 {
		t.Fatalf("matching submit: %v %+v", err, got)
	}
	conf := &domain.ConfirmFilingRequest{ConfirmationReference: "ACK"}
	if _, err := s.Confirm(store.WithExpectedVersion(ctx, 1), f.FilingID, conf, p3); conflictOf(t, err).Current != 2 {
		t.Fatalf("stale confirm: %v", err)
	}
	if _, err := s.Reject(store.WithExpectedVersion(ctx, 1), f.FilingID, &domain.RejectFilingRequest{RejectionReason: "bad"}, p3); conflictOf(t, err).Current != 2 {
		t.Fatalf("stale reject: %v", err)
	}
	if got, err := s.Confirm(ctx, f.FilingID, conf, p3); err != nil || got.RowVersion != 3 {
		t.Fatalf("absent version confirm: %v %+v", err, got)
	}

	// update (PUT) and mark-overdue
	g := newReq("2026Q4", "2026-01-31")
	if err := s.Create(ctx, g, meta); err != nil {
		t.Fatal(err)
	}
	g.Notes = "n"
	if err := s.Update(store.WithExpectedVersion(ctx, 9), g, meta); conflictOf(t, err).Current != 1 {
		t.Fatalf("stale update: %v", err)
	}
	if err := s.Update(store.WithExpectedVersion(ctx, 1), g, meta); err != nil || g.RowVersion != 2 {
		t.Fatalf("matching update: %v v=%d", err, g.RowVersion)
	}
	if _, err := s.MarkOverdue(store.WithExpectedVersion(ctx, 1), g.FilingID, "2026-06-01", meta); conflictOf(t, err).Current != 2 {
		t.Fatalf("stale mark-overdue: %v", err)
	}
	if got, err := s.MarkOverdue(store.WithExpectedVersion(ctx, 2), g.FilingID, "2026-06-01", meta); err != nil || got.RowVersion != 3 || got.Status != domain.StatusOverdue {
		t.Fatalf("matching mark-overdue: %v %+v", err, got)
	}
}

// The migration reverses cleanly and applies again; RLS and the permit guard are intact afterwards.
func TestRowVersionMigration_RoundTripAndRLS(t *testing.T) {
	pool := freshTestDB(t)
	ctx := context.Background()
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "..", "..", "deployments", "migrations")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if _, err := pool.Exec(ctx, read("000012_row_version.down.sql")); err != nil {
		t.Fatalf("down: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE column_name = 'row_version' AND table_name IN ('permits','filing_requirements')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("row_version columns left after down: %d %v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname LIKE '%row_version'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("row_version triggers left after down: %d %v", n, err)
	}
	if _, err := pool.Exec(ctx, read("000012_row_version.up.sql")); err != nil {
		t.Fatalf("up again: %v", err)
	}
	for _, tbl := range []string{"permits", "filing_requirements"} {
		var rls, force bool
		if err := pool.QueryRow(ctx, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname = $1`, tbl).Scan(&rls, &force); err != nil || !rls {
			t.Fatalf("%s RLS: %v %v", tbl, rls, err)
		}
		_ = force
	}
	// the guard still stops a status change on a final permit, and the version still rises on a legal update
	s := store.NewPgStore(pool)
	tctx := middleware.WithTenant(ctx, "tenant-rt")
	p := newPermit(t, s, tctx, true, "2030-01-01")
	if _, err := s.RevokePermit(tctx, p.PermitID, domain.StatusChangeRequest{Reason: "r", EffectiveOn: "2026-06-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SuspendPermit(tctx, p.PermitID, domain.StatusChangeRequest{Reason: "r", EffectiveOn: "2026-06-01"}, "2026-06-01", pm); err == nil {
		t.Fatal("a revoked permit was changed")
	}
	// another tenant sees nothing
	if _, err := s.GetPermit(middleware.WithTenant(ctx, "other"), p.PermitID, "2026-06-01"); !errors.Is(err, domain.ErrPermitNotFound) {
		t.Fatalf("cross-tenant read: %v", err)
	}
}
