package store_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/obligation-tracking-svc/internal/containment"
)

// Q7: a switch that stays overdue is re-announced once per elapsed interval bucket when
// CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL is set; unset (the default) announces once. Repeats only alert: they never
// release, restore or change a switch.

// overdueKeys lists the dedupe keys of every review-overdue event of one switch, in bucket order.
func overdueKeys(t *testing.T, pool *pgxpool.Pool, id string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT dedupe_key FROM outbox_events
		WHERE aggregate_id=$1 AND event_type IN ('containment.switch.review_overdue','tenant_containment.review_overdue')
		ORDER BY created_at, dedupe_key`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

func sweepN(t *testing.T, s *containment.Store, now time.Time, want int, why string) {
	t.Helper()
	if n, err := s.SweepOverdueReviews(context.Background(), now, 100); err != nil || n != want {
		t.Fatalf("%s: sweep = %d, %v, want %d", why, n, err, want)
	}
}

func TestQ7_Default_AnnouncesOnce_NoRepeatCount(t *testing.T) {
	s, pool := containmentStore(t)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	d := sw.ExpiresAt
	sweepN(t, s, d.Add(time.Hour), 1, "first")
	for _, h := range []time.Duration{2 * time.Hour, 30 * time.Hour, 400 * time.Hour} {
		sweepN(t, s, d.Add(h), 0, "no repeat configured")
	}
	// a zero or negative interval is the default as well
	sweepN(t, s.WithReviewOverdueRepeat(0), d.Add(500*time.Hour), 0, "zero interval")
	sweepN(t, s.WithReviewOverdueRepeat(-time.Hour), d.Add(500*time.Hour), 0, "negative interval")
	if got := overdueKeys(t, pool, sw.SwitchID); !reflect.DeepEqual(got, []string{"review-overdue:" + sw.SwitchID}) {
		t.Fatalf("keys %v", got)
	}
	var payload string
	if err := pool.QueryRow(context.Background(), `SELECT payload::text FROM outbox_events WHERE aggregate_id=$1`, sw.SwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, "overdue_repeat_count") {
		t.Fatalf("the default payload changed: %s", payload)
	}
}

func TestQ7_Repeats_OncePerBucket_EntityAndTenantWide_NeverChangesASwitch(t *testing.T) {
	s, pool := containmentStore(t)
	rep := s.WithReviewOverdueRepeat(6 * time.Hour)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	tw := tengage(t, s, "tenant-b")
	d := sw.ExpiresAt
	if tw.ExpiresAt.After(d) {
		d = tw.ExpiresAt // one clock for both switches: the later deadline, so every offset below is past both
	}

	// inside the first interval: bucket 0 (the legacy key), once however often the sweep ticks
	sweepN(t, rep, d.Add(time.Hour), 2, "bucket 0 (entity + tenant-wide)")
	sweepN(t, rep, d.Add(time.Hour+time.Minute), 0, "bucket 0 again")
	sweepN(t, rep, d.Add(5*time.Hour), 0, "still bucket 0")
	// bucket 1, then not again on every tick
	sweepN(t, rep, d.Add(7*time.Hour), 2, "bucket 1 (entity + tenant-wide)")
	sweepN(t, rep, d.Add(7*time.Hour), 0, "bucket 1 again")
	sweepN(t, rep, d.Add(11*time.Hour), 0, "bucket 1 later")
	// a skipped sweep window announces the bucket it lands in, not the ones in between
	sweepN(t, rep, d.Add(30*time.Hour), 2, "bucket 5")
	sweepN(t, rep, d.Add(31*time.Hour), 0, "bucket 5 again")

	wantEntity := []string{"review-overdue:" + sw.SwitchID, "review-overdue:" + sw.SwitchID + ":1", "review-overdue:" + sw.SwitchID + ":5"}
	if got := overdueKeys(t, pool, sw.SwitchID); !reflect.DeepEqual(got, wantEntity) {
		t.Fatalf("entity keys %v, want %v", got, wantEntity)
	}
	if got := overdueKeys(t, pool, tw.TenantSwitchID); len(got) != 3 || got[0] != "review-overdue:"+tw.TenantSwitchID || got[1] != "review-overdue:"+tw.TenantSwitchID+":1" {
		t.Fatalf("tenant-wide keys %v", got)
	}

	// the alert carries the repeat count
	for bucket, want := range map[string]string{"review-overdue:" + sw.SwitchID: `"overdue_repeat_count": 0`, "review-overdue:" + sw.SwitchID + ":5": `"overdue_repeat_count": 5`} {
		var payload string
		if err := pool.QueryRow(context.Background(), `SELECT payload::text FROM outbox_events WHERE aggregate_id=$1 AND dedupe_key=$2`, sw.SwitchID, bucket).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(payload, want) || !strings.Contains(payload, `"overdue_review": true`) {
			t.Fatalf("%s: payload lacks %s: %s", bucket, want, payload)
		}
	}

	// a repeat never changes a switch: still ENGAGED, same row version and deadline, still blocking, one audit row per alert
	a, _ := s.Get(tctx("tenant-a"), sw.SwitchID)
	if a.Status != containment.StatusEngaged || a.RowVersion != sw.RowVersion || !a.ExpiresAt.Equal(sw.ExpiresAt) {
		t.Fatalf("a repeat changed the switch: %+v", a)
	}
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization); !isContained(err) {
		t.Fatalf("a repeat released the switch: %v", err)
	}
	b, _ := s.TenantGet(tctx("tenant-b"), tw.TenantSwitchID)
	if b.Status != containment.StatusEngaged || b.RowVersion != tw.RowVersion || !b.ExpiresAt.Equal(tw.ExpiresAt) {
		t.Fatalf("a repeat changed the tenant-wide switch: %+v", b)
	}
	hist, _ := s.History(tctx("tenant-a"), sw.SwitchID)
	overdue := 0
	for _, h := range hist {
		if h.Action == "REVIEW_OVERDUE" {
			overdue++
		}
	}
	if overdue != 3 {
		t.Fatalf("audit rows REVIEW_OVERDUE = %d, want 3: %+v", overdue, hist)
	}
}

// A switch announced before repeats existed (legacy key) is not announced again for its first window on upgrade; the
// repeats continue from the bucket it has reached.
func TestQ7_UpgradeKeepsLegacyBucketZero(t *testing.T) {
	s, pool := containmentStore(t)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	d := sw.ExpiresAt
	sweepN(t, s, d.Add(time.Hour), 1, "announced before repeats existed")
	rep := s.WithReviewOverdueRepeat(6 * time.Hour)
	sweepN(t, rep, d.Add(2*time.Hour), 0, "upgrade, still bucket 0")
	sweepN(t, rep, d.Add(7*time.Hour), 1, "bucket 1")
	// repeats switched off again: back to once, and nothing new
	sweepN(t, s, d.Add(20*time.Hour), 0, "repeats off")
	if got := overdueKeys(t, pool, sw.SwitchID); len(got) != 2 || got[0] != "review-overdue:"+sw.SwitchID || got[1] != "review-overdue:"+sw.SwitchID+":1" {
		t.Fatalf("keys %v", got)
	}
}

func TestQ7_RestoredOrNotEngagedSwitchStopsRepeating(t *testing.T) {
	s, pool := containmentStore(t)
	rep := s.WithReviewOverdueRepeat(6 * time.Hour)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	pending := propose(t, s, tctx("tenant-c"), "le-1", containment.ClassDisputeFinalization) // never engaged
	d := sw.ExpiresAt
	sweepN(t, rep, d.Add(time.Hour), 1, "announce")
	rv, err := s.Review(tctx("tenant-a"), sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(tctx("tenant-a"), sw.SwitchID, rv.RowVersion, "recon-1", as("restorer-1")); err != nil {
		t.Fatal(err)
	}
	sweepN(t, rep, d.Add(7*time.Hour), 0, "restored switch")
	sweepN(t, rep, d.Add(70*time.Hour), 0, "restored switch, much later")
	if got := overdueKeys(t, pool, sw.SwitchID); len(got) != 1 {
		t.Fatalf("keys %v", got)
	}
	if got := overdueKeys(t, pool, pending.SwitchID); len(got) != 0 {
		t.Fatalf("a never-engaged switch was announced: %v", got)
	}
}

// The due-soon sweep is a separate signal with its own once-only key; a repeat interval does not affect it.
func TestQ7_DueSoonSweepUnaffected(t *testing.T) {
	s, pool := containmentStore(t)
	rep := s.WithReviewOverdueRepeat(6 * time.Hour)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	soon := sw.ExpiresAt.Add(-time.Hour)
	for i := 0; i < 2; i++ {
		want := 0
		if i == 0 {
			want = 1
		}
		if n, err := rep.SweepDueSoonReviews(context.Background(), soon, 24*time.Hour, 100); err != nil || n != want {
			t.Fatalf("due-soon pass %d = %d, %v, want %d", i, n, err, want)
		}
	}
	if n := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE aggregate_id=$1 AND event_type LIKE '%due_soon%'`, sw.SwitchID); n != 1 {
		t.Fatalf("due-soon events %d", n)
	}
	sweepN(t, rep, soon, 0, "not overdue yet")
	if got := overdueKeys(t, pool, sw.SwitchID); len(got) != 0 {
		t.Fatalf("overdue events before the deadline: %v", got)
	}
}
