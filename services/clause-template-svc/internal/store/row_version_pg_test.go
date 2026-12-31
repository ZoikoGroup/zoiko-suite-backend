package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"zoiko.io/clause-template-svc/internal/domain"
	"zoiko.io/clause-template-svc/internal/store"
)

func conflictOf(t *testing.T, err error) *domain.VersionConflict {
	t.Helper()
	var vc *domain.VersionConflict
	if !errors.As(err, &vc) {
		t.Fatalf("err = %v, want a version conflict", err)
	}
	return vc
}

func TestRowVersion_Clause_MatchMismatchAbsent(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	base := actorCtx("tenant-rv", "drafter-1")

	c := newClause("le-us", "drafter-1")
	if err := s.CreateClause(base, c); err != nil {
		t.Fatal(err)
	}
	if c.RowVersion != 1 {
		t.Fatalf("new clause row_version = %d, want 1", c.RowVersion)
	}

	// Mismatch: 409, current row_version reported, nothing changed.
	_, err := s.SubmitClauseForLegalReview(store.WithExpectedVersion(base, 9), c.ClauseID, "drafter-1")
	if vc := conflictOf(t, err); vc.Current != 1 || vc.Expected != 9 {
		t.Fatalf("conflict = %+v", vc)
	}
	got, _ := s.GetClause(base, c.ClauseID)
	if got.Status != domain.StatusDraft || got.RowVersion != 1 {
		t.Fatalf("a refused command changed the row: %s v%d", got.Status, got.RowVersion)
	}

	// Match: applied, and the response carries the new row_version.
	sub, err := s.SubmitClauseForLegalReview(store.WithExpectedVersion(base, 1), c.ClauseID, "drafter-1")
	if err != nil {
		t.Fatal(err)
	}
	if sub.RowVersion != 2 {
		t.Fatalf("submit row_version = %d, want 2", sub.RowVersion)
	}
	if got, _ = s.GetClause(base, c.ClauseID); got.RowVersion != 2 {
		t.Fatalf("stored row_version = %d", got.RowVersion)
	}

	// Stale expectation after the change.
	_, err = s.ApproveClause(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 1), c.ClauseID, "lead-1")
	if vc := conflictOf(t, err); vc.Current != 2 {
		t.Fatalf("conflict = %+v", vc)
	}

	// Absent: behaves as before.
	ap, err := s.ApproveClause(actorCtx("tenant-rv", "lead-1"), c.ClauseID, "lead-1")
	if err != nil {
		t.Fatal(err)
	}
	if ap.RowVersion != 3 {
		t.Fatalf("approve row_version = %d, want 3", ap.RowVersion)
	}
	act, err := s.ActivateClause(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 3), c.ClauseID, "lead-1")
	if err != nil || act.RowVersion != 4 {
		t.Fatalf("activate: %v v%v", err, act)
	}
	// The expected version is for the aggregate the command acts on: a new version of it checks the source.
	nv, err := s.NewClauseVersion(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 4), c.ClauseID)
	if err != nil || nv.RowVersion != 1 {
		t.Fatalf("new version: %v %+v", err, nv)
	}
	if _, err = s.NewClauseVersion(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 1), c.ClauseID); err == nil {
		t.Fatal("stale new-version was accepted")
	}
	conflictOf(t, err)
	// Activating the new version supersedes the source (a different row): the new version's expectation still holds.
	if _, err := s.SubmitClauseForLegalReview(store.WithExpectedVersion(base, 1), nv.ClauseID, "drafter-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveClause(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 2), nv.ClauseID, "lead-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActivateClause(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 3), nv.ClauseID, "lead-1"); err != nil {
		t.Fatalf("activate with predecessor supersede: %v", err)
	}
}

func TestRowVersion_UpdateAndMetadata(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := actorCtx("tenant-rv", "drafter-1")
	c := newClause("le-us", "drafter-1")
	if err := s.CreateClause(ctx, c); err != nil {
		t.Fatal(err)
	}
	c.Body = "Edited text."
	err := s.UpdateClause(store.WithExpectedVersion(ctx, 5), c, "edit")
	conflictOf(t, err)
	if g, _ := s.GetClause(ctx, c.ClauseID); g.Body == "Edited text." {
		t.Fatal("a refused update changed the body")
	}
	c.RowVersion = 0
	if err := s.UpdateClause(store.WithExpectedVersion(ctx, 1), c, "edit"); err != nil || c.RowVersion != 2 {
		t.Fatalf("update: %v v%d", err, c.RowVersion)
	}
	risk := "HIGH"
	_, err = s.UpdateClauseMetadata(store.WithExpectedVersion(ctx, 1), c.ClauseID, domain.ClauseMetadata{Risk: &risk})
	conflictOf(t, err)
	sum, err := s.UpdateClauseMetadata(store.WithExpectedVersion(ctx, 2), c.ClauseID, domain.ClauseMetadata{Risk: &risk})
	if err != nil || sum.RowVersion != 3 {
		t.Fatalf("metadata: %v %+v", err, sum)
	}
}

func TestRowVersion_TemplateAndDeviation(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := actorCtx("tenant-rv", "drafter-1")

	tpl := &domain.ContractTemplate{LegalEntityID: "le-us", Title: "MSA", ContractType: "MSA", ClauseIDs: []string{},
		JurisdictionID: "us-delaware", EffectiveFrom: "2026-01-01", CreatedBy: "drafter-1"}
	if err := s.CreateTemplate(ctx, tpl); err != nil {
		t.Fatal(err)
	}
	if tpl.RowVersion != 1 {
		t.Fatalf("template row_version = %d", tpl.RowVersion)
	}
	_, err := s.ApproveTemplate(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 4), tpl.TemplateID, "lead-1")
	if vc := conflictOf(t, err); vc.Current != 1 {
		t.Fatalf("%+v", vc)
	}
	if g, _ := s.GetTemplate(ctx, tpl.TemplateID); g.Status != domain.StatusDraft {
		t.Fatal("a refused approve changed the template")
	}
	ap, err := s.ApproveTemplate(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 1), tpl.TemplateID, "lead-1")
	if err != nil || ap.RowVersion != 2 {
		t.Fatalf("approve: %v %+v", err, ap)
	}
	_, err = s.ArchiveTemplate(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 1), tpl.TemplateID)
	conflictOf(t, err)
	ar, err := s.ArchiveTemplate(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 2), tpl.TemplateID)
	if err != nil || ar.RowVersion != 3 {
		t.Fatalf("archive: %v %+v", err, ar)
	}

	d := &domain.DeviationRule{LegalEntityID: "le-us", JurisdictionID: "us-delaware", RiskClassification: domain.RiskHigh,
		Description: "Cap at 2x", ProposedBy: "drafter-1"}
	if err := s.CreateDeviationRule(ctx, d); err != nil {
		t.Fatal(err)
	}
	_, err = s.ApproveDeviationRule(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 2), d.DeviationID, "lead-1")
	conflictOf(t, err)
	if g, _ := s.GetDeviationRule(ctx, d.DeviationID); g.Status != domain.DeviationStatusProposed || g.RowVersion != 1 {
		t.Fatal("a refused approve changed the rule")
	}
	da, err := s.ApproveDeviationRule(actorCtx("tenant-rv", "lead-1"), d.DeviationID, "lead-1")
	if err != nil || da.RowVersion != 2 {
		t.Fatalf("approve (no expectation): %v %+v", err, da)
	}
	_, err = s.RetireDeviationRule(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 1), d.DeviationID, "obsolete")
	conflictOf(t, err)
	rr, err := s.RetireDeviationRule(store.WithExpectedVersion(actorCtx("tenant-rv", "lead-1"), 2), d.DeviationID, "obsolete")
	if err != nil || rr.RowVersion != 3 {
		t.Fatalf("retire: %v %+v", err, rr)
	}
}

func TestRowVersion_TenantIsolationStillHolds(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	c := newClause("le-us", "drafter-1")
	if err := s.CreateClause(actorCtx("tenant-rv-a", "drafter-1"), c); err != nil {
		t.Fatal(err)
	}
	// Another tenant cannot see the row, so its expected_version is never even compared.
	_, err := s.SubmitClauseForLegalReview(store.WithExpectedVersion(actorCtx("tenant-rv-b", "x"), 1), c.ClauseID, "x")
	if !errors.Is(err, domain.ErrClauseNotFound) {
		t.Fatalf("err = %v, want clause not found", err)
	}
}

// TestRowVersion_MigrationDownUp applies 000007 down then up and checks the column and trigger come back.
func TestRowVersion_MigrationDownUp(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "../../deployments/migrations")
	run := func(name string) {
		sql, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	count := func() (cols, trigs int) {
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE column_name='row_version'
			AND table_name IN ('clauses','contract_templates','clause_deviation_rules')`).Scan(&cols)
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'trg\_%\_row\_version'`).Scan(&trigs)
		return
	}
	if c, tr := count(); c != 3 || tr != 3 {
		t.Fatalf("before: %d columns, %d triggers", c, tr)
	}
	run("000007_row_version.down.sql")
	if c, tr := count(); c != 0 || tr != 0 {
		t.Fatalf("after down: %d columns, %d triggers", c, tr)
	}
	// The earlier triggers (body hash) survive the down.
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname='trg_clauses_body_hash'`).Scan(&n)
	if n != 1 {
		t.Fatal("down removed an unrelated trigger")
	}
	run("000007_row_version.up.sql")
	if c, tr := count(); c != 3 || tr != 3 {
		t.Fatalf("after up: %d columns, %d triggers", c, tr)
	}
	// Idempotent re-apply.
	run("000007_row_version.up.sql")
}
