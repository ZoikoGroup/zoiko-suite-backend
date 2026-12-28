package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/containment"
)

// Q7: with CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL the overdue alert repeats once per elapsed interval, and never changes a
// switch. The sweep is given the clock, so the tests move "now" instead of rewriting the switch.

func TestQ7_DefaultUnchanged_AnnouncesOnce(t *testing.T) {
	s, pool := containmentStore(t) // no repeat interval configured
	bg := context.Background()
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch)
	tw := tengage(t, s, "tenant-a")
	base := sw.ExpiresAt
	if n, err := s.SweepOverdueReviews(bg, base.Add(time.Minute), 100); err != nil || n != 2 {
		t.Fatalf("first sweep = %d %v, want 2", n, err)
	}
	for _, d := range []time.Duration{2 * time.Hour, 48 * time.Hour, 20 * 24 * time.Hour} {
		if n, err := s.SweepOverdueReviews(bg, base.Add(d), 100); err != nil || n != 0 {
			t.Fatalf("sweep at +%s = %d %v, want 0 (announce once)", d, n, err)
		}
	}
	keys := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key = $1 OR dedupe_key = $2`, "review-overdue:"+sw.SwitchID, "review-overdue:"+tw.TenantSwitchID)
	if keys != 2 || scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%'`) != 2 {
		t.Fatalf("keys: %d", keys)
	}
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE aggregate_id=$1 AND event_type=$2`, sw.SwitchID, containment.EventReviewOverdue).Scan(&payload); err != nil || strings.Contains(payload, "overdue_bucket") {
		t.Fatalf("default payload must not carry a bucket: %v %s", err, payload)
	}
}

func TestQ7_RepeatsOncePerBucket_NeverChangesSwitch(t *testing.T) {
	s0, pool := containmentStore(t)
	s := s0.WithOverdueRepeat(24 * time.Hour)
	bg := context.Background()
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch)
	tw := tengage(t, s, "tenant-a")
	base := sw.ExpiresAt
	events := func() int {
		return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type IN ($1,$2)`, containment.EventReviewOverdue, containment.EventTenantReviewOverdue)
	}
	sweep := func(d time.Duration, want int) {
		t.Helper()
		if n, err := s.SweepOverdueReviews(bg, base.Add(d), 100); err != nil || n != want {
			t.Fatalf("sweep at +%s = %d %v, want %d", d, n, err, want)
		}
	}
	sweep(-time.Minute, 0)           // before the deadline
	sweep(time.Minute, 2)            // bucket 0 (legacy key)
	sweep(2*time.Hour, 0)            // same bucket, a later tick
	sweep(23*time.Hour, 0)           // same bucket
	sweep(24*time.Hour+time.Hour, 2) // bucket 1
	sweep(25*time.Hour+time.Minute, 0)
	sweep(49*time.Hour, 2) // bucket 2 (bucket 1 was skipped by no tick, here it was announced; 2 is new)
	sweep(49*time.Hour, 0)
	if events() != 6 {
		t.Fatalf("events = %d, want 6 (two switches x buckets 0,1,2)", events())
	}
	if scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key = $1`, "review-overdue:"+sw.SwitchID) != 1 ||
		scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key = $1`, "review-overdue:"+sw.SwitchID+":1") != 1 ||
		scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key = $1`, "review-overdue:"+tw.TenantSwitchID+":2") != 1 {
		t.Fatal("dedupe keys are not per (switch, bucket)")
	}
	// a skipped bucket (no sweep ran during bucket 3) is announced once, as the bucket the sweep finds
	sweep(5*24*time.Hour+time.Minute, 2)
	if scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key = $1`, "review-overdue:"+sw.SwitchID+":5") != 1 {
		t.Fatal("bucket 5 not announced")
	}
	// payload and audit carry the bucket
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE dedupe_key = $1`, "review-overdue:"+sw.SwitchID+":2").Scan(&payload); err != nil ||
		!strings.Contains(strings.ReplaceAll(payload, " ", ""), `"overdue_bucket":2`) || !strings.Contains(strings.ReplaceAll(payload, " ", ""), `"status":"ENGAGED"`) {
		t.Fatalf("payload: %v %s", err, payload)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM legal_containment_audit WHERE switch_id=$1 AND action='REVIEW_OVERDUE' AND detail->>'overdue_bucket' IS NOT NULL`, sw.SwitchID); got != 4 {
		t.Fatalf("entity audit rows with a bucket = %d, want 4", got)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM legal_tenant_containment_audit WHERE tenant_switch_id=$1 AND action='REVIEW_OVERDUE'`, tw.TenantSwitchID); got != 4 {
		t.Fatalf("tenant-wide audit rows = %d, want 4", got)
	}
	// never changes a switch: status, row_version, expires_at identical; still blocking
	var status string
	var ver int64
	var exp time.Time
	if err := pool.QueryRow(bg, `SELECT status, row_version, expires_at FROM legal_containment_switches WHERE switch_id=$1`, sw.SwitchID).Scan(&status, &ver, &exp); err != nil ||
		status != "ENGAGED" || ver != sw.RowVersion || !exp.Equal(sw.ExpiresAt) {
		t.Fatalf("entity switch changed: %s %d %s %v", status, ver, exp, err)
	}
	if err := pool.QueryRow(bg, `SELECT status, row_version, expires_at FROM legal_tenant_containment WHERE tenant_switch_id=$1`, tw.TenantSwitchID).Scan(&status, &ver, &exp); err != nil ||
		status != "ENGAGED" || ver != tw.RowVersion || !exp.Equal(tw.ExpiresAt) {
		t.Fatalf("tenant switch changed: %s %d %s %v", status, ver, exp, err)
	}
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch); !isContained(err) {
		t.Fatalf("the repeat released a switch: %v", err)
	}
}

func TestQ7_LegacyAnnouncedSwitchNotReannouncedOnUpgrade(t *testing.T) {
	s0, _ := containmentStore(t)
	bg := context.Background()
	sw := engage(t, s0, tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch)
	base := sw.ExpiresAt
	if n, err := s0.SweepOverdueReviews(bg, base.Add(time.Hour), 100); err != nil || n != 1 { // announced before the upgrade
		t.Fatalf("pre-upgrade sweep: %d %v", n, err)
	}
	s := s0.WithOverdueRepeat(24 * time.Hour) // upgrade: repeats on
	if n, err := s.SweepOverdueReviews(bg, base.Add(2*time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("bucket 0 was re-announced after the upgrade: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, base.Add(25*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("bucket 1 after the upgrade = %d %v, want 1", n, err)
	}
}

func TestQ7_RestoredAndCancelledSwitchesStop_DueSoonUnaffected(t *testing.T) {
	s0, pool := containmentStore(t)
	s := s0.WithOverdueRepeat(time.Hour)
	bg := context.Background()
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassSignatureDispatch)
	swB := engage(t, s, tctx("tenant-b"), "le-9", containment.ClassSignatureDispatch)
	prop := propose(t, s, tctx("tenant-c"), "le-1", containment.ClassSignatureDispatch)
	if _, err := s.Cancel(tctx("tenant-c"), prop.SwitchID, prop.RowVersion, as("canceller")); err != nil {
		t.Fatal(err)
	}
	base := swA.ExpiresAt
	if n, err := s.SweepOverdueReviews(bg, base.Add(time.Minute), 100); err != nil || n != 2 {
		t.Fatalf("first sweep = %d %v, want 2", n, err)
	}
	rv, err := s.Review(tctx("tenant-b"), swB.SwitchID, swB.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(tctx("tenant-b"), swB.SwitchID, rv.RowVersion, "recon-1", as("restorer-1")); err != nil {
		t.Fatal(err)
	}
	// hour 3: only the still-engaged switch repeats; the restored one and the cancelled proposal stay silent
	if n, err := s.SweepOverdueReviews(bg, base.Add(3*time.Hour+time.Minute), 100); err != nil || n != 1 {
		t.Fatalf("after restore/cancel sweep = %d %v, want 1", n, err)
	}
	if scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key LIKE $1`, "review-overdue:"+swB.SwitchID+":%") != 0 ||
		scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key LIKE $1`, "review-overdue:"+prop.SwitchID+"%") != 0 {
		t.Fatal("a restored or cancelled switch was announced again")
	}
	// the due-soon sweep keeps its own key and cadence, whether or not repeats are configured
	dueEvents := func() int {
		return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key LIKE 'review-due-soon:%'`)
	}
	before := dueEvents()
	if n, err := s.SweepReviewDueSoon(bg, base.Add(-2*time.Hour), 24*time.Hour, 100); err != nil || n < 1 {
		t.Fatalf("due-soon = %d %v", n, err)
	}
	if dueEvents() <= before {
		t.Fatal("due-soon sweep announced nothing")
	}
	if n, err := s.SweepReviewDueSoon(bg, base.Add(-2*time.Hour), 24*time.Hour, 100); err != nil || n != 0 {
		t.Fatalf("due-soon repeated: %d %v", n, err)
	}
}
