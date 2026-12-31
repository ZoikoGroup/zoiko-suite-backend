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

// Directive ZS-LEG-DEC-083 F6, review-due-soon: an ENGAGED switch (per-entity or tenant-wide) whose review deadline is inside the
// window raises ONE alert per switch and never releases, extends or changes the switch. The clock is passed in.

func TestF6_DueSoonSweep_EntityAndTenantWide_AlertsOnce_NeverChangesASwitch(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	cls := containment.ClassPermitEvidenceVerification
	swA := ctEngage(t, s, ctxTenant("tenant-a"), "le-1", cls)
	swB := ctEngage(t, s, ctxTenant("tenant-b"), "le-9", cls)
	twA := tengage(t, s, "tenant-a")
	ctPropose(t, s, ctxTenant("tenant-c"), "le-1", cls) // never engaged: never announced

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

	// outside the window (deadlines are 24h and 72h away): nothing
	if n, err := s.SweepDueSoonReviews(bg, time.Now(), time.Hour, 100); err != nil || n != 0 {
		t.Fatalf("sweep with the deadline outside the window = %d, %v", n, err)
	}
	// a 25h window reaches the two entity switches and the tenant-wide one (all expire in 24h)
	n, err := s.SweepDueSoonReviews(bg, time.Now(), 25*time.Hour, 100)
	if err != nil || n != 3 {
		t.Fatalf("25h window = %d, %v, want 3 (two entity switches, one tenant-wide)", n, err)
	}
	if count(containment.EventReviewDueSoon) != 2 || count(containment.EventTenantReviewDueSoon) != 1 {
		t.Fatalf("events: entity %d tenant-wide %d", count(containment.EventReviewDueSoon), count(containment.EventTenantReviewDueSoon))
	}
	var payload, entity string
	if err := pool.QueryRow(bg, `SELECT payload::text, COALESCE(legal_entity_id,'') FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventTenantReviewDueSoon, twA.TenantSwitchID).Scan(&payload, &entity); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{twA.TenantSwitchID, `"status": "ENGAGED"`, `"overdue_review": false`, "com.zoikosuite.legal.filing-tenant-containment.review-due-soon"} {
		if !strings.Contains(payload, want) {
			t.Fatalf("tenant-wide due-soon event lacks %q: %s", want, payload)
		}
	}
	if entity != "" {
		t.Fatalf("a tenant-wide event carries legal entity %q", entity)
	}
	if err := pool.QueryRow(bg, `SELECT payload::text, COALESCE(legal_entity_id,'') FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventReviewDueSoon, swA.SwitchID).Scan(&payload, &entity); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "com.zoikosuite.legal.filing-containment.review-due-soon") || entity != "le-1" || !strings.Contains(payload, `"aggregaterowversion"`) {
		t.Fatalf("entity due-soon event: %s", payload)
	}
	// idempotent: repeat passes, even with a wider window, announce nothing new
	for i := 0; i < 2; i++ {
		if n, err := s.SweepDueSoonReviews(bg, time.Now(), 100*time.Hour, 100); err != nil || n != 0 {
			t.Fatalf("repeat sweep #%d = %d, %v, want 0", i+1, n, err)
		}
	}
	if count(containment.EventReviewDueSoon) != 2 || count(containment.EventTenantReviewDueSoon) != 1 {
		t.Fatal("a repeat sweep duplicated an event")
	}
	// NEVER releases or changes a switch
	if got := snapshot("legal_containment_switches"); got != beforeSwitches {
		t.Fatalf("the sweep changed a switch row:\nbefore %s\nafter  %s", beforeSwitches, got)
	}
	if got := snapshot("legal_tenant_containment"); got != beforeTenant {
		t.Fatalf("the sweep changed a tenant-wide switch row:\nbefore %s\nafter  %s", beforeTenant, got)
	}
	if err := s.Check(ctxTenant("tenant-a"), "le-1", cls); !ctIsContained(err) {
		t.Fatalf("the sweep released a switch: %v", err)
	}
	hist, _ := s.History(ctxTenant("tenant-a"), swA.SwitchID)
	if last := hist[len(hist)-1]; last.Action != "REVIEW_DUE_SOON" || last.ActorID != containment.ReviewSweepActor || last.ToStatus != "ENGAGED" {
		t.Fatalf("audit trail: %+v", hist)
	}
	// a restored switch is not announced; an already overdue switch is left to the overdue alert; the overdue alert still works
	rv, err := s.Review(ctxTenant("tenant-b"), swB.SwitchID, swB.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(ctxTenant("tenant-b"), swB.SwitchID, rv.RowVersion, "recon-1", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	fresh := ctEngage(t, s, ctxTenant("tenant-d"), "le-5", cls)
	if n, err := s.SweepDueSoonReviews(bg, time.Now().Add(48*time.Hour), time.Hour, 100); err != nil || n != 0 {
		t.Fatalf("an already-overdue switch was announced as due soon: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(48*time.Hour), 100); err != nil || n < 1 {
		t.Fatalf("overdue sweep = %d %v", n, err)
	}
	if got, _ := s.Get(ctxTenant("tenant-d"), fresh.SwitchID); got.RowVersion != fresh.RowVersion || got.Status != containment.StatusEngaged {
		t.Fatalf("switch changed: %+v", got)
	}
	if n, err := s.SweepDueSoonReviews(bg, time.Now(), 0, 10); err == nil || n != 0 {
		t.Fatalf("a non-positive window must be refused: %d %v", n, err)
	}
}

// 000022 up / down / up: the down removes only the dedupe indexes (never a switch) and the up re-applies idempotently.
func TestF6_Migration000022_UpDownUp(t *testing.T) {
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
	up, down := read("000022_containment_review_due_soon.up.sql"), read("000022_containment_review_due_soon.down.sql")
	indexes := func() (n int) {
		if err := pool.QueryRow(bg, `SELECT count(*) FROM pg_indexes WHERE indexname LIKE 'uq%review_due_soon'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	if indexes() != 2 {
		t.Fatalf("after up: %d indexes", indexes())
	}
	ctEngage(t, s, ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification)
	if _, err := pool.Exec(bg, down); err != nil {
		t.Fatalf("down: %v", err)
	}
	if indexes() != 0 {
		t.Fatalf("down left %d indexes", indexes())
	}
	if err := s.Check(ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification); !ctIsContained(err) {
		t.Fatalf("down released a containment: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(bg, up); err != nil {
			t.Fatalf("up #%d: %v", i+1, err)
		}
	}
	if indexes() != 2 {
		t.Fatalf("after re-up: %d indexes", indexes())
	}
	if n, err := s.SweepDueSoonReviews(bg, time.Now(), 48*time.Hour, 10); err != nil || n != 1 {
		t.Fatalf("sweep after re-up = %d, %v", n, err)
	}
}

// The sweep, run through a NOSUPERUSER NOBYPASSRLS role, finds the switches of every tenant, announces each once in its own
// tenant and changes none.
func TestF6_DueSoonSweep_WorksForANonSuperuserRole(t *testing.T) {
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
	st := containment.NewStore(app)
	var before string
	if err := admin.QueryRow(bg, `SELECT string_agg(x::text, '|' ORDER BY x::text) FROM legal_containment_switches x`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if n, err := st.SweepDueSoonReviews(bg, time.Now(), 100*time.Hour, 100); err != nil || n != 3 {
		t.Fatalf("non-superuser sweep = %d, %v, want 3 across two tenants", n, err)
	}
	if n, err := st.SweepDueSoonReviews(bg, time.Now(), 100*time.Hour, 100); err != nil || n != 0 {
		t.Fatalf("repeat = %d, %v", n, err)
	}
	var after string
	if err := admin.QueryRow(bg, `SELECT string_agg(x::text, '|' ORDER BY x::text) FROM legal_containment_switches x`).Scan(&after); err != nil || after != before {
		t.Fatalf("the sweep changed a switch (%v)", err)
	}
}
