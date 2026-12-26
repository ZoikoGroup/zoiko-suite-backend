package store_test

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/containment"
)

// Directive ZS-LEG-DEC-083 F6: an ENGAGED switch (per-entity or tenant-wide) past its review deadline raises ONE overdue-review
// event per switch and never releases, extends or otherwise changes the switch. The sweep is given the clock, so the tests move
// "now" past the deadline instead of rewriting the switch.

func countOutbox(t *testing.T, pool *pgxpool.Pool, eventType string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE event_type=$1`, eventType).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestF6_OverdueReviewSweep_EntityAndTenantWide_AlertsOnce_NeverReleases(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassShareFilingCertification)
	swB := engage(t, s, tctx("tenant-b"), "le-9", containment.ClassShareFilingCertification)
	twA := tengage(t, s, "tenant-a")
	// a proposed (never engaged) switch is never announced
	propose(t, s, tctx("tenant-c"), "le-1", containment.ClassShareFilingCertification)
	tpropose(t, s, "tenant-d")

	// before the deadline: nothing
	if n, err := s.SweepOverdueReviews(bg, time.Now(), 100); err != nil || n != 0 {
		t.Fatalf("sweep before the deadline = %d, %v", n, err)
	}
	late := time.Now().Add(48 * time.Hour)
	n, err := s.SweepOverdueReviews(bg, late, 100)
	if err != nil || n != 3 {
		t.Fatalf("sweep after the deadline = %d, %v, want 3 (two entity switches, one tenant-wide)", n, err)
	}
	if countOutbox(t, pool, containment.EventReviewOverdue) != 2 || countOutbox(t, pool, containment.EventTenantReviewOverdue) != 1 {
		t.Fatalf("events: entity %d tenant-wide %d", countOutbox(t, pool, containment.EventReviewOverdue), countOutbox(t, pool, containment.EventTenantReviewOverdue))
	}
	// the event names the switch and says it is overdue and still engaged
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventTenantReviewOverdue, twA.TenantSwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{twA.TenantSwitchID, `"overdue_review": true`, `"status": "ENGAGED"`, "com.zoikosuite.legal.corporate-tenant-containment.review-overdue"} {
		if !strings.Contains(payload, want) {
			t.Fatalf("tenant-wide overdue event lacks %q: %s", want, payload)
		}
	}
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventReviewOverdue, swA.SwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "com.zoikosuite.legal.share-filing-containment-switch.review-overdue") || !strings.Contains(payload, `"legal_entity_id": "le-1"`) {
		t.Fatalf("entity overdue event: %s", payload)
	}
	// idempotent: a second pass (and a third) announces nothing new
	for i := 0; i < 2; i++ {
		if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
			t.Fatalf("repeat sweep #%d = %d, %v, want 0", i+1, n, err)
		}
	}
	if countOutbox(t, pool, containment.EventReviewOverdue) != 2 || countOutbox(t, pool, containment.EventTenantReviewOverdue) != 1 {
		t.Fatal("a repeat sweep duplicated an event")
	}
	// NEVER releases or changes anything: still ENGAGED, same version, still blocking
	for _, c := range []struct {
		ctx context.Context
		le  string
	}{{tctx("tenant-a"), "le-1"}, {tctx("tenant-b"), "le-9"}} {
		if err := s.Check(c.ctx, c.le, containment.ClassShareFilingCertification); !isContained(err) {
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
	// the audit trail gained exactly one REVIEW_OVERDUE row per switch
	hist, _ := s.History(tctx("tenant-a"), swA.SwitchID)
	if len(hist) < 1 || hist[len(hist)-1].Action != "REVIEW_OVERDUE" || hist[len(hist)-1].ActorID != containment.ReviewSweepActor {
		t.Fatalf("audit trail: %+v", hist)
	}
	var overdueAudits int
	if err := pool.QueryRow(bg, `SELECT (SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_OVERDUE') + (SELECT count(*) FROM legal_tenant_containment_audit WHERE action='REVIEW_OVERDUE')`).Scan(&overdueAudits); err != nil || overdueAudits != 3 {
		t.Fatalf("REVIEW_OVERDUE audit rows = %d (%v), want 3", overdueAudits, err)
	}
	// the independent restore flow still works for an overdue switch, and a restored switch is never announced afterwards
	rv, err := s.Review(tctx("tenant-b"), swB.SwitchID, swB.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil {
		t.Fatalf("review of an overdue switch: %v", err)
	}
	if _, err := s.Restore(tctx("tenant-b"), swB.SwitchID, rv.RowVersion, "recon-1", as("restorer-1")); err != nil {
		t.Fatalf("restore of an overdue switch: %v", err)
	}
	engage(t, s, tctx("tenant-b"), "le-9", containment.ClassShareFilingCertification)
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("a fresh switch inside its window was announced: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, late.Add(72*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("the new switch, once past its own deadline = %d %v, want 1", n, err)
	}
}

// A switch whose expires_at is really in the past (rewritten here as a superuser) is announced, keeps blocking, and the
// sweep leaves the row exactly as it found it.
func TestF6_OverdueReviewSweep_RealPastDeadline_RowUntouched(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	sw := tengage(t, s, "tenant-a")
	for _, q := range []string{
		`ALTER TABLE legal_tenant_containment DISABLE TRIGGER trg_legal_tenant_containment_guard`,
		`ALTER TABLE legal_tenant_containment DROP CONSTRAINT ck_tenant_containment_window`,
		`UPDATE legal_tenant_containment SET expires_at = now() - interval '1 hour' WHERE tenant_switch_id='` + sw.TenantSwitchID + `'`,
		`ALTER TABLE legal_tenant_containment ENABLE TRIGGER trg_legal_tenant_containment_guard`,
	} {
		if _, err := pool.Exec(bg, q); err != nil {
			t.Fatal(q, err)
		}
	}
	var before, after string
	row := `SELECT row(t.*)::text FROM legal_tenant_containment t WHERE tenant_switch_id=$1`
	if err := pool.QueryRow(bg, row, sw.TenantSwitchID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SweepOverdueReviews(bg, time.Now(), 100); err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v, want 1", n, err)
	}
	if err := pool.QueryRow(bg, row, sw.TenantSwitchID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("the sweep modified the switch row:\nbefore %s\nafter  %s", before, after)
	}
	for _, c := range allClasses() {
		if err := s.Check(tctx("tenant-a"), "le-1", c); !isContained(err) {
			t.Fatalf("an overdue switch released %s: %v", c, err)
		}
	}
}

// 000023 is policies only: up twice is harmless, down removes just the scan policies and touches no switch.
func TestF6_Migration000023_UpDownUp_TouchesNoSwitch(t *testing.T) {
	s, pool := containmentStore(t)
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
	up, down := read("000023_containment_review_overdue_scan.up.sql"), read("000023_containment_review_overdue_scan.down.sql")
	policies := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE policyname IN ('legal_containment_switches_overdue_scan','legal_tenant_containment_overdue_scan')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassShareFilingCertification)
	if _, err := pool.Exec(ctx, up); err != nil || policies() != 2 {
		t.Fatalf("up twice: %v, policies %d", err, policies())
	}
	if _, err := pool.Exec(ctx, down); err != nil || policies() != 0 {
		t.Fatalf("down: %v, policies %d", err, policies())
	}
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassShareFilingCertification); !isContained(err) {
		t.Fatalf("down released a switch: %v", err)
	}
	got, _ := s.Get(tctx("tenant-a"), sw.SwitchID)
	if got.Status != containment.StatusEngaged || got.RowVersion != sw.RowVersion {
		t.Fatalf("down changed the switch: %+v", got)
	}
	if _, err := pool.Exec(ctx, up); err != nil || policies() != 2 {
		t.Fatalf("up after down: %v, policies %d", err, policies())
	}
}

// F6 end to end as a NOSUPERUSER, NOBYPASSRLS role: the whole sweep (cross-tenant scan, per-tenant announcement, audit row)
// works under forced RLS, announces each tenant's switch once, and leaves every switch engaged at the same version.
func TestF6_OverdueReviewSweep_WorksForANonSuperuserRole(t *testing.T) {
	env := rlsnsuSetup(t)
	bg := context.Background()
	u := *env.dsn
	u.User = url.UserPassword(rlsnsuRole, rlsnsuPass)
	pool, err := pgxpool.New(bg, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var super, bypass bool
	if err := pool.QueryRow(bg, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass); err != nil || super || bypass {
		t.Fatalf("pool role must be non-superuser and non-BYPASSRLS (super=%v bypass=%v err=%v)", super, bypass, err)
	}
	s := containment.NewStore(pool)
	swA := engage(t, s, tctx("tenant-ns-a"), "le-1", containment.ClassShareFilingCertification)
	swB := engage(t, s, tctx("tenant-ns-b"), "le-2", containment.ClassShareFilingCertification)
	twB := tengage(t, s, "tenant-ns-b")

	late := time.Now().Add(48 * time.Hour)
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 3 {
		t.Fatalf("non-superuser sweep = %d, %v, want 3 across two tenants", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
		t.Fatalf("repeat non-superuser sweep = %d, %v, want 0", n, err)
	}
	var entity, wide, audits int
	if err := env.admin.QueryRow(bg, `SELECT
		(SELECT count(*) FROM outbox_events WHERE event_type=$1),
		(SELECT count(*) FROM outbox_events WHERE event_type=$2),
		(SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_OVERDUE') + (SELECT count(*) FROM legal_tenant_containment_audit WHERE action='REVIEW_OVERDUE')`,
		containment.EventReviewOverdue, containment.EventTenantReviewOverdue).Scan(&entity, &wide, &audits); err != nil {
		t.Fatal(err)
	}
	if entity != 2 || wide != 1 || audits != 3 {
		t.Fatalf("events entity %d tenant-wide %d audit rows %d, want 2, 1, 3", entity, wide, audits)
	}
	a, _ := s.Get(tctx("tenant-ns-a"), swA.SwitchID)
	b, _ := s.Get(tctx("tenant-ns-b"), swB.SwitchID)
	tw, _ := s.TenantGet(tctx("tenant-ns-b"), twB.TenantSwitchID)
	if a.Status != containment.StatusEngaged || a.RowVersion != swA.RowVersion || b.Status != containment.StatusEngaged || b.RowVersion != swB.RowVersion ||
		tw.Status != containment.StatusEngaged || tw.RowVersion != twB.RowVersion {
		t.Fatalf("the non-superuser sweep changed a switch: %+v %+v %+v", a, b, tw)
	}
}
