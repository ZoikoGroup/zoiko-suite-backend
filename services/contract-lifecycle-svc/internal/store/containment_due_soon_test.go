package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/containment"
)

// Directive ZS-LEG-DEC-083 F6: an ENGAGED switch (per-entity or tenant-wide) whose review deadline falls inside the window
// raises ONE review-due-soon event, and never releases, extends or otherwise changes the switch. The sweep is given the
// clock, so the test moves "now" instead of rewriting the switch.
func TestF6_ReviewDueSoonSweep_EntityAndTenantWide_AlertsOnce_NeverChangesASwitch(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch)
	twA := tengage(t, s, "tenant-a")
	propose(t, s, tctx("tenant-c"), "le-1", containment.ClassSignatureDispatch) // never engaged: never announced

	count := func(eventType string) int {
		return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, eventType)
	}
	var expires time.Time
	if err := pool.QueryRow(bg, `SELECT expires_at FROM legal_containment_switches WHERE switch_id=$1`, swA.SwitchID).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	window := 6 * time.Hour
	// far from the deadline: nothing
	if n, err := s.SweepReviewDueSoon(bg, expires.Add(-30*24*time.Hour), window, 100); err != nil || n != 0 {
		t.Fatalf("sweep outside the window = %d, %v", n, err)
	}
	if _, err := s.SweepReviewDueSoon(bg, time.Now(), 0, 100); err == nil {
		t.Fatal("a zero window must be refused")
	}
	// inside the window of the entity switch
	inWindow := expires.Add(-time.Hour)
	n, err := s.SweepReviewDueSoon(bg, inWindow, 24*time.Hour, 100)
	if err != nil || n < 1 {
		t.Fatalf("sweep inside the window = %d, %v", n, err)
	}
	if count(containment.EventReviewDueSoon) != 1 {
		t.Fatalf("entity due-soon events = %d, want 1", count(containment.EventReviewDueSoon))
	}
	// the tenant-wide switch (24h+ from now) is announced once the clock is inside its own window
	var twExpires time.Time
	if err := pool.QueryRow(bg, `SELECT expires_at FROM legal_tenant_containment WHERE tenant_switch_id=$1`, twA.TenantSwitchID).Scan(&twExpires); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SweepReviewDueSoon(bg, twExpires.Add(-time.Hour), window, 100); err != nil {
		t.Fatal(err)
	}
	if count(containment.EventTenantReviewDueSoon) != 1 {
		t.Fatalf("tenant-wide due-soon events = %d, want 1", count(containment.EventTenantReviewDueSoon))
	}
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1`, containment.EventTenantReviewDueSoon).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	flat := strings.ReplaceAll(payload, " ", "")
	if !strings.Contains(flat, "contract-tenant-containment.review-due-soon") || strings.Contains(flat, `"legalentityid"`) {
		t.Fatalf("tenant-wide due-soon event: %s", payload)
	}
	// idempotent: many more ticks inside the window announce nothing new
	for i := 0; i < 3; i++ {
		if _, err := s.SweepReviewDueSoon(bg, inWindow.Add(time.Duration(i)*time.Minute), 24*time.Hour, 100); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SweepReviewDueSoon(bg, twExpires.Add(-time.Hour), window, 100); err != nil {
			t.Fatal(err)
		}
	}
	if count(containment.EventReviewDueSoon) != 1 || count(containment.EventTenantReviewDueSoon) != 1 {
		t.Fatal("a repeat sweep duplicated a due-soon event")
	}
	// past the deadline it is no longer "due soon" (the overdue sweep owns that)
	if _, err := s.SweepReviewDueSoon(bg, expires.Add(time.Minute), window, 100); err != nil {
		t.Fatal(err)
	}
	// never releases or changes: still ENGAGED, same version, still blocking
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch); !isContained(err) {
		t.Fatalf("the due-soon sweep released a switch: %v", err)
	}
	a, _ := s.Get(tctx("tenant-a"), swA.SwitchID)
	tw, _ := s.TenantGet(tctx("tenant-a"), twA.TenantSwitchID)
	if a.Status != containment.StatusEngaged || a.RowVersion != swA.RowVersion || tw.Status != containment.StatusEngaged || tw.RowVersion != twA.RowVersion {
		t.Fatalf("the sweep changed a switch: %+v %+v", a, tw)
	}
	hist, _ := s.History(tctx("tenant-a"), swA.SwitchID)
	last := hist[len(hist)-1]
	if last.Action != "REVIEW_DUE_SOON" || last.ActorID != containment.ReviewSweepActor || last.RowVersion != swA.RowVersion {
		t.Fatalf("audit trail: %+v", hist)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM legal_tenant_containment_audit WHERE tenant_switch_id=$1 AND action='REVIEW_DUE_SOON'`, twA.TenantSwitchID); got != 1 {
		t.Fatalf("tenant-wide due-soon audit rows = %d, want 1", got)
	}
}
