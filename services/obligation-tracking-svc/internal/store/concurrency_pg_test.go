package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

func TestRowVersion_StartsAtOne_AndEveryChangeBumpsIt(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-rv")

	o := newObligation("le-us", "drafter-1")
	if err := s.CreateObligation(ctx, o); err != nil {
		t.Fatal(err)
	}
	if o.RowVersion != 1 {
		t.Fatalf("created row_version = %d, want 1", o.RowVersion)
	}
	got, _ := s.GetObligation(ctx, o.ObligationID)
	if got.RowVersion != 1 {
		t.Fatalf("read row_version = %d, want 1", got.RowVersion)
	}
	o.Title = "retitled"
	if err := s.UpdateObligation(ctx, o); err != nil {
		t.Fatal(err)
	}
	if o.RowVersion != 2 {
		t.Fatalf("after update row_version = %d, want 2", o.RowVersion)
	}
	a, err := s.Schedule(ctx, o.ObligationID, &domain.ScheduleObligationRequest{TriggerDescription: "t", CalculationMethod: "c", ScheduledBy: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	if a.RowVersion != 3 {
		t.Fatalf("after schedule row_version = %d, want 3", a.RowVersion)
	}
	got, _ = s.GetObligation(ctx, o.ObligationID)
	if got.RowVersion != 3 {
		t.Fatalf("stored row_version = %d, want 3", got.RowVersion)
	}
}

func TestExpectedVersion_Store_MatchMismatchAbsent(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-rv")
	events := func(id string) (n int) {
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_id=$1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	o := activeObligation(t, s, ctx, "tenant-rv", "le-us", "2027-06-01", "MEDIUM", domain.ScheduleBasis{})
	if o.RowVersion != 2 {
		t.Fatalf("active row_version = %d, want 2", o.RowVersion)
	}
	before := events(o.ObligationID)

	// mismatch: refused with the current version, nothing changed, no event emitted
	_, err := s.MarkDue(store.WithExpectedVersion(ctx, 1), o.ObligationID, "ops")
	var vc domain.VersionConflict
	if !errors.As(err, &vc) || vc.Current != 2 {
		t.Fatalf("mismatch returned %v, want VersionConflict{Current:2}", err)
	}
	cur, _ := s.GetObligation(ctx, o.ObligationID)
	if cur.Status != domain.ObligationStatusActive || cur.RowVersion != 2 {
		t.Fatalf("a refused write changed the row: status=%s row_version=%d", cur.Status, cur.RowVersion)
	}
	if events(o.ObligationID) != before {
		t.Fatal("a refused write emitted an event")
	}

	// match: succeeds, version moves to 3
	due, err := s.MarkDue(store.WithExpectedVersion(ctx, 2), o.ObligationID, "ops")
	if err != nil {
		t.Fatalf("match: %v", err)
	}
	if due.RowVersion != 3 || due.Status != domain.ObligationStatusDue {
		t.Fatalf("match result row_version=%d status=%s, want 3 DUE", due.RowVersion, due.Status)
	}

	// the stale caller (still holding 2) is now refused, the fresh one is not
	if _, err := s.MarkInProgress(store.WithExpectedVersion(ctx, 2), o.ObligationID, "ops"); !errors.As(err, &vc) || vc.Current != 3 {
		t.Fatalf("stale write returned %v, want VersionConflict{Current:3}", err)
	}

	// absent: behaves exactly as before
	ip, err := s.MarkInProgress(ctx, o.ObligationID, "ops")
	if err != nil || ip.RowVersion != 4 {
		t.Fatalf("absent: err=%v row_version=%v, want success at 4", err, ip)
	}

	// evidence recording takes the same lock and honours the expectation, without bumping the aggregate
	if _, err := s.RecordEvidence(store.WithExpectedVersion(ctx, 1), o.ObligationID, domain.RecordEvidenceRequest{Kind: "NOTICE", Reference: "vault://n1"}); !errors.As(err, &vc) {
		t.Fatalf("evidence with stale version returned %v, want VersionConflict", err)
	}
	if n, _ := s.CountEvidence(ctx, o.ObligationID, domain.EvidenceNotice); n != 0 {
		t.Fatal("a refused evidence write was stored")
	}
	if _, err := s.RecordEvidence(store.WithExpectedVersion(ctx, 4), o.ObligationID, domain.RecordEvidenceRequest{Kind: "NOTICE", Reference: "vault://n1"}); err != nil {
		t.Fatalf("evidence with current version: %v", err)
	}

	// a different tenant cannot see or touch it, with or without a version
	if _, err := s.MarkDue(store.WithExpectedVersion(tenantCtx("tenant-other"), 4), o.ObligationID, "ops"); !errors.Is(err, domain.ErrObligationNotFound) {
		t.Fatalf("cross-tenant returned %v, want not found", err)
	}
}

func TestRowVersion_DueSweepBumpsIt(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-rv")
	o := activeObligation(t, s, ctx, "tenant-rv", "le-us", "2020-01-01", "MEDIUM", domain.ScheduleBasis{})
	if _, err := s.MarkDueSweep(context.Background(), time.Now(), 100); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetObligation(ctx, o.ObligationID)
	if got.Status != domain.ObligationStatusDue || got.RowVersion != o.RowVersion+1 {
		t.Fatalf("after sweep status=%s row_version=%d, want DUE %d", got.Status, got.RowVersion, o.RowVersion+1)
	}
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMigration000006_DownUpRoundTrip_KeepsRLSAndGuards(t *testing.T) {
	pool := openTestPool(t)
	bg := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(bg, sql); err != nil {
			t.Fatalf("exec: %v", err)
		}
	}
	hasColumn := func() (b bool) {
		_ = pool.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name='obligations' AND column_name='row_version')`).Scan(&b)
		return
	}
	hasTrigger := func() (b bool) {
		_ = pool.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='trg_obligations_row_version')`).Scan(&b)
		return
	}
	if !hasColumn() || !hasTrigger() {
		t.Fatal("migration 000006 up did not leave the column and trigger in place")
	}

	exec(readMigration(t, "000006_obligation_row_version.down.sql"))
	if hasColumn() || hasTrigger() {
		t.Fatal("down left the column or trigger behind")
	}
	exec(readMigration(t, "000006_obligation_row_version.down.sql")) // down is idempotent
	exec(readMigration(t, "000006_obligation_row_version.up.sql"))
	exec(readMigration(t, "000006_obligation_row_version.up.sql")) // and so is up
	if !hasColumn() || !hasTrigger() {
		t.Fatal("up after down did not restore the column and trigger")
	}

	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-rt")
	o := activeObligation(t, s, ctx, "tenant-rt", "le-us", "2027-06-01", "MEDIUM", domain.ScheduleBasis{SourceSpan: "cl 1"})
	if o.RowVersion != 2 {
		t.Fatalf("row_version after round trip = %d, want 2 (created at 1, scheduled once)", o.RowVersion)
	}
	if _, err := s.GetObligation(tenantCtx("tenant-other"), o.ObligationID); !errors.Is(err, domain.ErrObligationNotFound) {
		t.Fatalf("another tenant read the obligation after the round trip: %v", err)
	}
	var forced, enabled bool
	if err := pool.QueryRow(bg, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE relname='obligations'`).Scan(&enabled, &forced); err != nil || !enabled || !forced {
		t.Fatalf("RLS on obligations: enabled=%v forced=%v err=%v", enabled, forced, err)
	}
	// the append-only guard on evidence is untouched
	if _, err := pool.Exec(bg, `UPDATE obligation_evidence SET reference='x' WHERE obligation_id=$1`, o.ObligationID); err == nil {
		t.Fatal("evidence became updatable")
	}
}
