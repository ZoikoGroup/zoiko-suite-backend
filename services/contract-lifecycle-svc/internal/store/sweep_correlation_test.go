package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/containment"
	"zoiko.io/contract-lifecycle-svc/internal/events"
)

// Per-run system correlation id on sweep events (decision of 28 Dec 2026): every event one sweep run emits carries the same
// system-originated id as correlation and causation; two runs differ; human-command events keep theirs; the dedupe key
// does not involve the id, so a later run re-announces nothing.

func TestSweepRun_SystemCorrelationId_PerRun_DedupeUnchanged_HumanEventsUntouched(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch)
	twA := tengage(t, s, "tenant-a")
	late := time.Now().Add(48 * time.Hour)

	corrOf := func(id string) (string, string) {
		var col, payloadCorr string
		if err := pool.QueryRow(bg, `SELECT COALESCE(correlation_id,''), COALESCE(payload->>'correlationid','')||'|'||COALESCE(payload->>'causationid','') FROM outbox_events WHERE aggregate_id=$1 AND event_type LIKE '%review_overdue'`, id).Scan(&col, &payloadCorr); err != nil {
			t.Fatal(err)
		}
		return col, payloadCorr
	}

	// run 1: both the entity switch and the tenant-wide switch
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 2 {
		t.Fatalf("run 1 = %d, %v", n, err)
	}
	c1, p1 := corrOf(swA.SwitchID)
	c2, p2 := corrOf(twA.TenantSwitchID)
	if !strings.HasPrefix(c1, events.SweepCorrelationPrefix) || c1 != c2 {
		t.Fatalf("one run must share one system id: %q vs %q", c1, c2)
	}
	if p1 != c1+"|"+c1 || p2 != c1+"|"+c1 {
		t.Fatalf("payload correlation/causation = %q / %q, want both %q", p1, p2, c1)
	}

	// dedupe holds across runs: a second run announces nothing and writes no row
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
		t.Fatalf("run 2 = %d, %v, want 0 (dedupe key must not depend on the correlation id)", n, err)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type LIKE '%review_overdue'`); got != 2 {
		t.Fatalf("overdue events = %d, want 2", got)
	}

	// a new switch announced by a later run gets a different id
	swB := engage(t, s, tctx("tenant-b"), "le-9", containment.ClassSignatureDispatch)
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 1 {
		t.Fatalf("run 3 = %d, %v", n, err)
	}
	if c3, _ := corrOf(swB.SwitchID); !strings.HasPrefix(c3, events.SweepCorrelationPrefix) || c3 == c1 {
		t.Fatalf("a later run reused the id: %q vs %q", c3, c1)
	}

	// due-soon is a run of its own and also carries a system id
	swC := engage(t, s, tctx("tenant-c"), "le-5", containment.ClassSignatureDispatch)
	if n, err := s.SweepReviewDueSoon(bg, time.Now(), 48*time.Hour, 100); err != nil || n < 1 {
		t.Fatalf("due-soon = %d, %v", n, err)
	}
	var dcorr string
	if err := pool.QueryRow(bg, `SELECT correlation_id FROM outbox_events WHERE aggregate_id=$1 AND event_type LIKE '%review_due_soon'`, swC.SwitchID).Scan(&dcorr); err != nil || !strings.HasPrefix(dcorr, events.SweepCorrelationPrefix) {
		t.Fatalf("due-soon correlation %q, %v", dcorr, err)
	}

	// human-command events keep the correlation the command supplied
	var human int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM outbox_events WHERE correlation_id LIKE 'corr-%'`).Scan(&human); err != nil || human == 0 {
		t.Fatalf("human events lost their correlation id: %d, %v", human, err)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE correlation_id LIKE 'corr-%' AND event_type LIKE '%review_%'`); got != 0 {
		t.Fatalf("a human event was given a sweep marker or vice versa: %d", got)
	}
}
