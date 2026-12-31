package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/containment"
)

// Directive ZS-LEG-DEC-083 F6, review-due-soon: an ENGAGED switch (per-entity or tenant-wide) whose review deadline falls inside the
// window raises ONE event per switch; the alert never releases, extends or otherwise changes the switch. The sweep is given the
// clock, so the tests move "now" instead of rewriting the switch.
func TestF6_ReviewDueSoonSweep_EntityAndTenantWide_AlertsOnce_NeverChangesAnything(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	twA := tengage(t, s, "tenant-a")
	propose(t, s, tctx("tenant-c"), "le-1", containment.ClassDisputeFinalization) // PROPOSED: never announced

	count := func(eventType string) int {
		return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, eventType)
	}
	window := 6 * time.Hour
	// the deadline is further away than the window: nothing
	if n, err := s.SweepDueSoonReviews(bg, swA.ExpiresAt.Add(-window-time.Hour), window, 100); err != nil || n != 0 {
		t.Fatalf("sweep before the window = %d, %v", n, err)
	}
	// a window of zero announces nothing at all
	if n, err := s.SweepDueSoonReviews(bg, swA.ExpiresAt.Add(-time.Minute), 0, 100); err != nil || n != 0 {
		t.Fatalf("zero window = %d, %v", n, err)
	}
	// inside the window of both deadlines (the tenant-wide one expires no earlier than the entity one minus a few seconds: use the later)
	at := swA.ExpiresAt
	if twA.ExpiresAt.After(at) {
		at = twA.ExpiresAt
	}
	at = at.Add(-time.Hour)
	n, err := s.SweepDueSoonReviews(bg, at, window, 100)
	if err != nil || n != 2 {
		t.Fatalf("sweep inside the window = %d, %v, want 2 (one entity switch, one tenant-wide)", n, err)
	}
	if count(containment.EventReviewDueSoon) != 1 || count(containment.EventTenantReviewDueSoon) != 1 {
		t.Fatalf("events: entity %d tenant-wide %d", count(containment.EventReviewDueSoon), count(containment.EventTenantReviewDueSoon))
	}
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventTenantReviewDueSoon, twA.TenantSwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{twA.TenantSwitchID, `"review_due_soon": true`, `"status": "ENGAGED"`, "com.zoikosuite.legal.obligation-tenant-containment.review-due-soon", `"aggregaterowversion"`} {
		if !strings.Contains(payload, want) {
			t.Fatalf("tenant-wide due-soon event lacks %q: %s", want, payload)
		}
	}
	if strings.Contains(payload, "legalentityid") {
		t.Fatalf("a tenant-wide event must carry no legal entity: %s", payload)
	}
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventReviewDueSoon, swA.SwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "com.zoikosuite.legal.dispute-containment-switch.review-due-soon") || !strings.Contains(payload, `"legal_entity_id": "le-1"`) {
		t.Fatalf("entity due-soon event: %s", payload)
	}
	// idempotent: another pass, and a later pass still inside the window, announce nothing new
	for _, when := range []time.Time{at, at.Add(30 * time.Minute)} {
		if n, err := s.SweepDueSoonReviews(bg, when, window, 100); err != nil || n != 0 {
			t.Fatalf("repeat sweep = %d, %v, want 0", n, err)
		}
	}
	if count(containment.EventReviewDueSoon) != 1 || count(containment.EventTenantReviewDueSoon) != 1 {
		t.Fatal("a repeat sweep duplicated an event")
	}
	// NEVER releases or changes anything
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization); !isContained(err) {
		t.Fatalf("the alert released a switch: %v", err)
	}
	a, _ := s.Get(tctx("tenant-a"), swA.SwitchID)
	if a.Status != containment.StatusEngaged || a.RowVersion != swA.RowVersion || !a.ExpiresAt.Equal(swA.ExpiresAt) {
		t.Fatalf("the alert changed a switch: %+v", a)
	}
	tw, _ := s.TenantGet(tctx("tenant-a"), twA.TenantSwitchID)
	if tw.Status != containment.StatusEngaged || tw.RowVersion != twA.RowVersion || !tw.ExpiresAt.Equal(twA.ExpiresAt) {
		t.Fatalf("the alert changed the tenant-wide switch: %+v", tw)
	}
	hist, _ := s.History(tctx("tenant-a"), swA.SwitchID)
	if len(hist) == 0 || hist[len(hist)-1].Action != "REVIEW_DUE_SOON" || hist[len(hist)-1].ActorID != containment.ReviewSweepActor {
		t.Fatalf("audit trail: %+v", hist)
	}
	// a switch already past its deadline is the overdue sweep's, not due-soon's; the two alerts are independent events
	if n, err := s.SweepDueSoonReviews(bg, swA.ExpiresAt.Add(time.Hour), window, 100); err != nil || n != 0 {
		t.Fatalf("a past-deadline switch was announced as due soon: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, swA.ExpiresAt.Add(time.Hour), 100); err != nil || n < 1 {
		t.Fatalf("the overdue sweep must still announce it: %d %v", n, err)
	}
}
