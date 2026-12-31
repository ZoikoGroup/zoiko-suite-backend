package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/containment"
)

// Directive ZS-LEG-DEC-083 F6: an ENGAGED switch (per-entity or tenant-wide) within the configured window of its review
// deadline raises ONE review-due-soon event per switch and deadline, and never releases, extends or changes the switch.
func TestF6_DueSoonSweep_EntityAndTenantWide_AlertsOnce_NeverChangesAnything(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassShareFilingCertification)
	twA := tengage(t, s, "tenant-a")
	propose(t, s, tctx("tenant-c"), "le-1", containment.ClassShareFilingCertification) // never engaged: never announced
	tpropose(t, s, "tenant-d")

	now := time.Now()
	// deadlines are 24h out: a 1h window does not reach them, and a disabled window announces nothing
	if n, err := s.SweepDueSoonReviews(bg, now, time.Hour, 100); err != nil || n != 0 {
		t.Fatalf("outside the window = %d, %v", n, err)
	}
	if n, err := s.SweepDueSoonReviews(bg, now.Add(23*time.Hour), 0, 100); err != nil || n != 0 {
		t.Fatalf("a disabled window announced %d, %v", n, err)
	}
	inside := now.Add(23*time.Hour + 30*time.Minute)
	n, err := s.SweepDueSoonReviews(bg, inside, time.Hour, 100)
	if err != nil || n != 2 {
		t.Fatalf("inside the window = %d, %v, want 2 (one entity switch, one tenant-wide)", n, err)
	}
	if countOutbox(t, pool, containment.EventReviewDueSoon) != 1 || countOutbox(t, pool, containment.EventTenantReviewDueSoon) != 1 {
		t.Fatal("expected one event per switch")
	}
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1`, containment.EventTenantReviewDueSoon).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{twA.TenantSwitchID, `"status": "ENGAGED"`, "com.zoikosuite.legal.corporate-tenant-containment.review-due-soon"} {
		if !strings.Contains(payload, want) {
			t.Fatalf("tenant-wide due-soon event lacks %q: %s", want, payload)
		}
	}
	if strings.Contains(payload, `"legalentityid"`) {
		t.Fatalf("a tenant-wide event must not carry a legal entity: %s", payload)
	}
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1`, containment.EventReviewDueSoon).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "com.zoikosuite.legal.share-filing-containment-switch.review-due-soon") || !strings.Contains(payload, `"legal_entity_id": "le-1"`) {
		t.Fatalf("entity due-soon event: %s", payload)
	}
	// idempotent: later ticks inside the same window announce nothing new
	for i := 0; i < 3; i++ {
		if n, err := s.SweepDueSoonReviews(bg, inside.Add(time.Duration(i)*time.Minute), time.Hour, 100); err != nil || n != 0 {
			t.Fatalf("repeat sweep #%d = %d, %v, want 0", i+1, n, err)
		}
	}
	if countOutbox(t, pool, containment.EventReviewDueSoon) != 1 || countOutbox(t, pool, containment.EventTenantReviewDueSoon) != 1 {
		t.Fatal("a repeat sweep duplicated an event")
	}
	// past the deadline it is the overdue sweep's, not due-soon's
	if n, err := s.SweepDueSoonReviews(bg, now.Add(48*time.Hour), time.Hour, 100); err != nil || n != 0 {
		t.Fatalf("a past-deadline switch was announced as due soon: %d %v", n, err)
	}
	// NEVER releases or changes anything
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassShareFilingCertification); !isContained(err) {
		t.Fatalf("the sweep released a switch: %v", err)
	}
	a, _ := s.Get(tctx("tenant-a"), swA.SwitchID)
	tw, _ := s.TenantGet(tctx("tenant-a"), twA.TenantSwitchID)
	if a.Status != containment.StatusEngaged || a.RowVersion != swA.RowVersion || tw.Status != containment.StatusEngaged || tw.RowVersion != twA.RowVersion {
		t.Fatalf("the sweep changed a switch: %+v %+v", a, tw)
	}
	var audits int
	if err := pool.QueryRow(bg, `SELECT (SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_DUE_SOON') + (SELECT count(*) FROM legal_tenant_containment_audit WHERE action='REVIEW_DUE_SOON')`).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("REVIEW_DUE_SOON audit rows = %d (%v), want 2", audits, err)
	}
	// the overdue sweep still works independently afterwards
	if n, err := s.SweepOverdueReviews(bg, now.Add(48*time.Hour), 100); err != nil || n != 2 {
		t.Fatalf("overdue after due-soon = %d %v, want 2", n, err)
	}
}

// A switch restored before it is announced is never announced.
func TestF6_DueSoonSweep_RestoredSwitchIsNotAnnounced(t *testing.T) {
	s, _ := containmentStore(t)
	bg := context.Background()
	sw := engage(t, s, tctx("tenant-b"), "le-9", containment.ClassShareFilingCertification)
	rv, err := s.Review(tctx("tenant-b"), sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(tctx("tenant-b"), sw.SwitchID, rv.RowVersion, "recon-1", as("restorer-1")); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SweepDueSoonReviews(bg, time.Now().Add(23*time.Hour+30*time.Minute), time.Hour, 100); err != nil || n != 0 {
		t.Fatalf("a restored switch was announced: %d %v", n, err)
	}
}
