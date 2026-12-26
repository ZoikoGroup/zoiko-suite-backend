package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/containment"
)

// Directive ZS-LEG-DEC-083 F6: an ENGAGED switch (per-entity or tenant-wide) past its review deadline raises ONE overdue-review
// event per switch and never releases, extends or otherwise changes the switch. The sweep is given the clock, so the tests move
// "now" past the deadline instead of rewriting the switch.

func TestF6_OverdueReviewSweep_EntityAndTenantWide_AlertsOnce_NeverReleases(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	// two tenants, each with an engaged per-entity switch and (tenant-a, tenant-b) a tenant-wide one
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	swB := engage(t, s, tctx("tenant-b"), "le-9", containment.ClassDisputeFinalization)
	twA := tengage(t, s, "tenant-a")
	// a proposed (never engaged) switch and a restored one are never announced
	propose(t, s, tctx("tenant-c"), "le-1", containment.ClassDisputeFinalization)

	count := func(eventType string) int {
		return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, eventType)
	}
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
	// the event names the switch and says it is overdue and still engaged
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventTenantReviewOverdue, twA.TenantSwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{twA.TenantSwitchID, `"overdue_review": true`, `"status": "ENGAGED"`, "com.zoikosuite.legal.obligation-tenant-containment.review-overdue"} {
		if !strings.Contains(payload, want) {
			t.Fatalf("tenant-wide overdue event lacks %q: %s", want, payload)
		}
	}
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventReviewOverdue, swA.SwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "com.zoikosuite.legal.dispute-containment-switch.review-overdue") || !strings.Contains(payload, `"legal_entity_id": "le-1"`) {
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
	// NEVER releases or changes anything: still ENGAGED, same version, still blocking, no extra history except the alert
	for _, c := range []struct {
		ctx context.Context
		le  string
	}{{tctx("tenant-a"), "le-1"}, {tctx("tenant-b"), "le-9"}} {
		if err := s.Check(c.ctx, c.le, containment.ClassDisputeFinalization); !isContained(err) {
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
	if len(hist) != 3 || hist[2].Action != "REVIEW_OVERDUE" || hist[2].ActorID != containment.ReviewSweepActor {
		t.Fatalf("audit trail: %+v", hist)
	}
	// the independent restore flow still works for an overdue switch, and a restored switch is never announced afterwards
	rv, err := s.Review(tctx("tenant-b"), swB.SwitchID, swB.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil {
		t.Fatalf("review of an overdue switch: %v", err)
	}
	if _, err := s.Restore(tctx("tenant-b"), swB.SwitchID, rv.RowVersion, "recon-1", as("restorer-1")); err != nil {
		t.Fatalf("restore of an overdue switch: %v", err)
	}
	engage(t, s, tctx("tenant-b"), "le-9", containment.ClassDisputeFinalization)
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("a fresh switch inside its window was announced: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, late.Add(72*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("the new switch, once past its own deadline = %d %v, want 1", n, err)
	}
}
