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

	"zoiko.io/filing-tracker-svc/internal/containment"
)

// Directive ZS-LEG-DEC-083 F6: an ENGAGED switch (per-entity or tenant-wide) past its review deadline raises ONE overdue-review
// event per switch and never releases, extends or otherwise changes the switch. The sweep is given the clock, so the tests move
// "now" past the deadline instead of rewriting the switch.

func TestF6_OverdueReviewSweep_EntityAndTenantWide_AlertsOnce_NeverReleases(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	cls := containment.ClassPermitEvidenceVerification
	swA := ctEngage(t, s, ctxTenant("tenant-a"), "le-1", cls)
	swB := ctEngage(t, s, ctxTenant("tenant-b"), "le-9", cls)
	twA := tengage(t, s, "tenant-a")
	// a proposed (never engaged) switch is never announced
	ctPropose(t, s, ctxTenant("tenant-c"), "le-1", cls)

	count := func(eventType string) int {
		var n int
		if err := pool.QueryRow(bg, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, eventType).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	snapshot := func(table string) string {
		var out string
		if err := pool.QueryRow(bg, `SELECT COALESCE(string_agg(x::text, '|' ORDER BY x::text), '') FROM `+table+` x`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	beforeSwitches, beforeTenant := snapshot("legal_containment_switches"), snapshot("legal_tenant_containment")

	// before the deadline: nothing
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
	// the event names the switch, says it is overdue and still engaged, and carries a canonical type
	var payload, entity string
	if err := pool.QueryRow(bg, `SELECT payload::text, COALESCE(legal_entity_id,'') FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventTenantReviewOverdue, twA.TenantSwitchID).Scan(&payload, &entity); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{twA.TenantSwitchID, `"overdue_review": true`, `"status": "ENGAGED"`, "com.zoikosuite.legal.filing-tenant-containment.review-overdue"} {
		if !strings.Contains(payload, want) {
			t.Fatalf("tenant-wide overdue event lacks %q: %s", want, payload)
		}
	}
	if entity != "" {
		t.Fatalf("a tenant-wide event carries legal entity %q", entity)
	}
	if err := pool.QueryRow(bg, `SELECT payload::text, COALESCE(legal_entity_id,'') FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventReviewOverdue, swA.SwitchID).Scan(&payload, &entity); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "com.zoikosuite.legal.filing-containment.review-overdue") || !strings.Contains(payload, `"legal_entity_id": "le-1"`) || entity != "le-1" {
		t.Fatalf("entity overdue event: %s", payload)
	}
	// idempotent: a second pass (and a third) announces nothing new
	for i := 0; i < 2; i++ {
		if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
			t.Fatalf("repeat sweep #%d = %d, %v, want 0", i+1, n, err)
		}
	}
	if count(containment.EventReviewOverdue) != 2 || count(containment.EventTenantReviewOverdue) != 1 {
		t.Fatal("a repeat sweep duplicated an event")
	}
	// NEVER releases or changes a switch: every column of every switch row is identical, still blocking
	if got := snapshot("legal_containment_switches"); got != beforeSwitches {
		t.Fatalf("the sweep changed a switch row:\nbefore %s\nafter  %s", beforeSwitches, got)
	}
	if got := snapshot("legal_tenant_containment"); got != beforeTenant {
		t.Fatalf("the sweep changed a tenant-wide switch row:\nbefore %s\nafter  %s", beforeTenant, got)
	}
	for _, c := range []struct{ tenant, le string }{{"tenant-a", "le-1"}, {"tenant-b", "le-9"}} {
		if err := s.Check(ctxTenant(c.tenant), c.le, cls); !ctIsContained(err) {
			t.Fatalf("the sweep released a switch: %v", err)
		}
	}
	a, _ := s.Get(ctxTenant("tenant-a"), swA.SwitchID)
	if a.Status != containment.StatusEngaged || a.RowVersion != swA.RowVersion {
		t.Fatalf("switch after sweep: %+v", a)
	}
	tw, _ := s.TenantGet(ctxTenant("tenant-a"), twA.TenantSwitchID)
	if tw.Status != containment.StatusEngaged || tw.RowVersion != twA.RowVersion {
		t.Fatalf("tenant-wide switch after sweep: %+v", tw)
	}
	hist, _ := s.History(ctxTenant("tenant-a"), swA.SwitchID)
	if len(hist) != 3 || hist[2].Action != "REVIEW_OVERDUE" || hist[2].ActorID != containment.ReviewSweepActor {
		t.Fatalf("audit trail: %+v", hist)
	}
	thist, _ := s.TenantHistory(ctxTenant("tenant-a"), twA.TenantSwitchID)
	if last := thist[len(thist)-1]; last.Action != "REVIEW_OVERDUE" || last.ActorID != containment.ReviewSweepActor {
		t.Fatalf("tenant-wide audit trail: %+v", thist)
	}
	// the independent restore flow still works for an overdue switch, and a restored switch is never announced afterwards
	rv, err := s.Review(ctxTenant("tenant-b"), swB.SwitchID, swB.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil {
		t.Fatalf("review of an overdue switch: %v", err)
	}
	if _, err := s.Restore(ctxTenant("tenant-b"), swB.SwitchID, rv.RowVersion, "recon-1", ctActor("restorer-1")); err != nil {
		t.Fatalf("restore of an overdue switch: %v", err)
	}
	ctEngage(t, s, ctxTenant("tenant-b"), "le-9", cls)
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("a fresh switch inside its window was announced: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, late.Add(72*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("the new switch, once past its own deadline = %d %v, want 1", n, err)
	}
}

// A backlog of already-announced switches larger than the scan limit must not hide a new overdue switch.
func TestF6_OverdueReviewSweep_AnnouncedBacklogDoesNotStarveNewSwitches(t *testing.T) {
	s, _ := containmentStore(t)
	bg := context.Background()
	ctEngage(t, s, ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification)
	ctEngage(t, s, ctxTenant("tenant-a"), "le-2", containment.ClassPermitEvidenceVerification)
	late := time.Now().Add(48 * time.Hour)
	if n, err := s.SweepOverdueReviews(bg, late, 1); err != nil || n != 1 {
		t.Fatalf("first pass with limit 1 = %d, %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, late, 1); err != nil || n != 1 {
		t.Fatalf("second pass must reach the other switch = %d, %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, late, 1); err != nil || n != 0 {
		t.Fatalf("third pass = %d, %v", n, err)
	}
}

// 000021 up / down / up: the down removes only the scan policies and dedupe indexes (never a switch), and the up re-applies.
func TestF6_Migration000021_UpDownUp(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up, down := read("000021_containment_review_overdue.up.sql"), read("000021_containment_review_overdue.down.sql")
	exists := func() (policies, indexes int) {
		if err := pool.QueryRow(bg, `SELECT count(*) FROM pg_policies WHERE policyname LIKE '%overdue_scan'`).Scan(&policies); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(bg, `SELECT count(*) FROM pg_indexes WHERE indexname LIKE 'uq%review_overdue'`).Scan(&indexes); err != nil {
			t.Fatal(err)
		}
		return
	}
	if p, i := exists(); p != 4 || i != 2 {
		t.Fatalf("after up: %d policies, %d indexes", p, i)
	}
	ctEngage(t, s, ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification)
	// migrations roll back in reverse order: 000023 (which widens these indexes) goes first and comes back last
	up23, down23 := read("000023_containment_review_overdue_repeat.up.sql"), read("000023_containment_review_overdue_repeat.down.sql")
	if _, err := pool.Exec(bg, down23); err != nil {
		t.Fatalf("000023 down: %v", err)
	}
	if _, err := pool.Exec(bg, down); err != nil {
		t.Fatalf("down: %v", err)
	}
	if p, i := exists(); p != 0 || i != 0 {
		t.Fatalf("down left %d policies, %d indexes", p, i)
	}
	// the switch survived the rollback and still blocks
	if err := s.Check(ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification); !ctIsContained(err) {
		t.Fatalf("down released a containment: %v", err)
	}
	if _, err := pool.Exec(bg, up); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if _, err := pool.Exec(bg, up); err != nil {
		t.Fatalf("up is not idempotent: %v", err)
	}
	if p, i := exists(); p != 4 || i != 2 {
		t.Fatalf("after re-up: %d policies, %d indexes", p, i)
	}
	if _, err := pool.Exec(bg, up23); err != nil {
		t.Fatalf("000023 up again: %v", err)
	}
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(48*time.Hour), 10); err != nil || n != 1 {
		t.Fatalf("sweep after re-up = %d, %v", n, err)
	}
}

// The real sweep, run through a pool that connects as a NOSUPERUSER, NOBYPASSRLS role, finds the overdue switches of every
// tenant, announces each once in its own tenant, and changes no switch.
func TestF6_OverdueReviewSweep_WorksForANonSuperuserRole(t *testing.T) {
	env := rlsnsuSetup(t)
	bg := context.Background()
	admin, err := pgxpool.New(bg, env.dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	seed := containment.NewStore(admin)
	cls := containment.ClassPermitEvidenceVerification
	ctEngage(t, seed, ctxTenant("tenant-a"), "le-1", cls)
	ctEngage(t, seed, ctxTenant("tenant-b"), "le-2", cls)
	tengage(t, seed, "tenant-b")

	u := *env.dsn
	u.User = url.UserPassword(rlsnsuRole, rlsnsuPass)
	app, err := pgxpool.New(bg, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	var super, bypass bool
	if err := app.QueryRow(bg, `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass); err != nil || super || bypass {
		t.Fatalf("sweep role must be non-superuser and non-BYPASSRLS (%v %v %v)", super, bypass, err)
	}
	st := containment.NewStore(app)
	var before string
	if err := admin.QueryRow(bg, `SELECT string_agg(x::text, '|' ORDER BY x::text) FROM legal_containment_switches x`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	late := time.Now().Add(48 * time.Hour)
	if n, err := st.SweepOverdueReviews(bg, late, 100); err != nil || n != 3 {
		t.Fatalf("non-superuser sweep = %d, %v, want 3 across two tenants", n, err)
	}
	if n, err := st.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
		t.Fatalf("repeat non-superuser sweep = %d, %v", n, err)
	}
	var after string
	var events int
	if err := admin.QueryRow(bg, `SELECT string_agg(x::text, '|' ORDER BY x::text) FROM legal_containment_switches x`).Scan(&after); err != nil || after != before {
		t.Fatalf("the sweep changed a switch (%v)", err)
	}
	if err := admin.QueryRow(bg, `SELECT count(*) FROM outbox_events WHERE event_type IN ($1,$2)`, containment.EventReviewOverdue, containment.EventTenantReviewOverdue).Scan(&events); err != nil || events != 3 {
		t.Fatalf("overdue events = %d (%v)", events, err)
	}
	if err := seed.Check(ctxTenant("tenant-a"), "le-1", cls); !ctIsContained(err) {
		t.Fatalf("the sweep released a switch: %v", err)
	}
}
