package store_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/containment"
)

// Directive ZS-LEG-DEC-083 F6: an ENGAGED switch (per-entity or tenant-wide) past its review deadline raises ONE overdue-review
// event per switch and never releases, extends or otherwise changes the switch. The sweep is given the clock, so the tests move
// "now" past the deadline instead of rewriting the switch.

func scalarInt(t *testing.T, pool *pgxpool.Pool, q string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestF6_OverdueReviewSweep_EntityAndTenantWide_AlertsOnce_NeverReleases(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch)
	swB := engage(t, s, tctx("tenant-b"), "le-9", containment.ClassSignatureDispatch)
	twA := tengage(t, s, "tenant-a")
	// a proposed (never engaged) switch is never announced
	propose(t, s, tctx("tenant-c"), "le-1", containment.ClassSignatureDispatch)

	count := func(eventType string) int {
		return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, eventType)
	}
	if n, err := s.SweepOverdueReviews(bg, time.Now(), 100); err != nil || n != 0 {
		t.Fatalf("sweep before the deadline = %d, %v", n, err)
	}
	late := time.Now().Add(48 * time.Hour)
	n, err := s.SweepOverdueReviews(bg, late, 100)
	if err != nil || n != 3 {
		t.Fatalf("sweep after the deadline = %d, %v, want 3 (two entity switches, one tenant-wide)", n, err)
	}
	if count(containment.EventReviewOverdue) != 2 || count(containment.EventTenantReviewOverdue) != 1 {
		t.Fatalf("events: entity %d tenant-wide %d", count(containment.EventReviewOverdue), count(containment.EventTenantReviewOverdue))
	}
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventTenantReviewOverdue, twA.TenantSwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{twA.TenantSwitchID, "com.zoikosuite.legal.contract-tenant-containment.review-overdue"} {
		if !strings.Contains(payload, want) {
			t.Fatalf("tenant-wide overdue event lacks %q: %s", want, payload)
		}
	}
	if !strings.Contains(strings.ReplaceAll(payload, " ", ""), `"overdue_review":true`) || !strings.Contains(strings.ReplaceAll(payload, " ", ""), `"status":"ENGAGED"`) {
		t.Fatalf("tenant-wide overdue event does not say overdue and still engaged: %s", payload)
	}
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventReviewOverdue, swA.SwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "com.zoikosuite.legal.contract-containment-switch.review-overdue") || !strings.Contains(strings.ReplaceAll(payload, " ", ""), `"legal_entity_id":"le-1"`) {
		t.Fatalf("entity overdue event: %s", payload)
	}
	// idempotent: later passes announce nothing new
	for i := 0; i < 2; i++ {
		if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
			t.Fatalf("repeat sweep #%d = %d, %v, want 0", i+1, n, err)
		}
	}
	if count(containment.EventReviewOverdue) != 2 || count(containment.EventTenantReviewOverdue) != 1 {
		t.Fatal("a repeat sweep duplicated an event")
	}
	// never releases or changes anything: still ENGAGED, same version, still blocking
	for _, c := range []struct {
		ctx context.Context
		le  string
	}{{tctx("tenant-a"), "le-1"}, {tctx("tenant-b"), "le-9"}} {
		if err := s.Check(c.ctx, c.le, containment.ClassSignatureDispatch); !isContained(err) {
			t.Fatalf("the sweep released a switch: %v", err)
		}
	}
	a, _ := s.Get(tctx("tenant-a"), swA.SwitchID)
	b, _ := s.Get(tctx("tenant-b"), swB.SwitchID)
	if a.Status != containment.StatusEngaged || a.RowVersion != swA.RowVersion || b.Status != containment.StatusEngaged || b.RowVersion != swB.RowVersion {
		t.Fatalf("the sweep changed a switch: %+v %+v", a, b)
	}
	tw, _ := s.TenantGet(tctx("tenant-a"), twA.TenantSwitchID)
	if tw.Status != containment.StatusEngaged || tw.RowVersion != twA.RowVersion {
		t.Fatalf("the sweep changed the tenant-wide switch: %+v", tw)
	}
	hist, _ := s.History(tctx("tenant-a"), swA.SwitchID)
	if len(hist) < 2 || hist[len(hist)-1].Action != "REVIEW_OVERDUE" || hist[len(hist)-1].ActorID != containment.ReviewSweepActor || hist[len(hist)-1].RowVersion != swA.RowVersion {
		t.Fatalf("audit trail: %+v", hist)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM legal_tenant_containment_audit WHERE tenant_switch_id=$1 AND action='REVIEW_OVERDUE'`, twA.TenantSwitchID); got != 1 {
		t.Fatalf("tenant-wide overdue audit rows = %d, want 1", got)
	}
	// the independent restore flow still works for an overdue switch, and a restored switch is never announced afterwards
	rv, err := s.Review(tctx("tenant-b"), swB.SwitchID, swB.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil {
		t.Fatalf("review of an overdue switch: %v", err)
	}
	if _, err := s.Restore(tctx("tenant-b"), swB.SwitchID, rv.RowVersion, "recon-1", as("restorer-1")); err != nil {
		t.Fatalf("restore of an overdue switch: %v", err)
	}
	engage(t, s, tctx("tenant-b"), "le-9", containment.ClassSignatureDispatch)
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("a fresh switch inside its window was announced: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, late.Add(72*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("the new switch, once past its own deadline = %d %v, want 1", n, err)
	}
}

func TestF6_ScanPolicyMigration_UpDownUp(t *testing.T) {
	_, pool := containmentStore(t)
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up, down := read("000040_containment_review_overdue_scan.up.sql"), read("000040_containment_review_overdue_scan.down.sql")
	policies := func() int {
		return scalarInt(t, pool, `SELECT count(*) FROM pg_policies WHERE policyname IN ('legal_containment_switches_overdue_scan','legal_tenant_containment_overdue_scan')`)
	}
	if policies() != 2 {
		t.Fatalf("policies after up = %d", policies())
	}
	if _, err := pool.Exec(ctx, up); err != nil { // idempotent
		t.Fatalf("up twice: %v", err)
	}
	if _, err := pool.Exec(ctx, down); err != nil {
		t.Fatalf("down: %v", err)
	}
	if policies() != 0 {
		t.Fatalf("policies after down = %d", policies())
	}
	if _, err := pool.Exec(ctx, down); err != nil { // idempotent
		t.Fatalf("down twice: %v", err)
	}
	if _, err := pool.Exec(ctx, up); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if policies() != 2 {
		t.Fatalf("policies after up again = %d", policies())
	}
}
