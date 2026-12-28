package store_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/board-resolutions-svc/internal/containment"
	"zoiko.io/board-resolutions-svc/internal/events"
)

// Directive ZS-LEG-DEC-083 F6: an ENGAGED switch (per-entity or tenant-wide) past its review deadline raises ONE overdue-review
// event per switch and never releases, extends or otherwise changes the switch. The sweep is given the clock, so the tests move
// "now" past the deadline instead of rewriting the switch.

func scalarInt(t *testing.T, pool *pgxpool.Pool, q string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestF6_OverdueReviewSweep_EntityAndTenantWide_AlertsOnce_NeverReleases(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	swA := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassVoteCast)
	swB := engage(t, s, tctx("tenant-b"), "le-9", containment.ClassVoteCast)
	twA := tengage(t, s, "tenant-a")
	// a proposed (never engaged) switch is never announced
	propose(t, s, tctx("tenant-c"), "le-1", containment.ClassVoteCast)
	// events written by the engage flow so far, so the counts below isolate the overdue events
	count := func(eventType string) int {
		return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, eventType)
	}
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
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventTenantReviewOverdue, twA.TenantSwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{twA.TenantSwitchID, `"overdue_review":true`, `"status":"ENGAGED"`, "com.zoikosuite.legal.resolution-tenant-containment.review-overdue"} {
		if !strings.Contains(strings.ReplaceAll(payload, " ", ""), want) {
			t.Fatalf("tenant-wide overdue event lacks %q: %s", want, payload)
		}
	}
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, containment.EventReviewOverdue, swA.SwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "com.zoikosuite.legal.resolution-containment-switch.review-overdue") || !strings.Contains(strings.ReplaceAll(payload, " ", ""), `"legal_entity_id":"le-1"`) {
		t.Fatalf("entity overdue event: %s", payload)
	}
	// A10 publication validation (what EVENT_STRICT_PAYLOAD=true enforces): the per-entity event passes in full
	rows, err := pool.Query(bg, `SELECT payload FROM outbox_events WHERE event_type IN ($1,$2)`, containment.EventReviewOverdue, containment.EventTenantReviewOverdue)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		// A tenant-wide switch has no legal entity, and which id such an event carries is open (E1: a tenant-scope sentinel,
		// not a fake entity). Like every existing tenant-wide event it therefore lacks legalentityid, and nothing else.
		want := []string{}
		if strings.Contains(string(raw), `"tenant_containment.review_overdue"`) {
			want = []string{"legalentityid"}
		}
		if v := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); strings.Join(v.Missing, ",") != strings.Join(want, ",") {
			rows.Close()
			t.Fatalf("overdue event A10 validation missing %v, want %v: %s", v.Missing, want, raw)
		}
		checked++
	}
	rows.Close()
	if checked != 3 {
		t.Fatalf("validated %d events, want 3", checked)
	}
	// idempotent: later passes announce nothing new
	for i := 0; i < 2; i++ {
		if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
			t.Fatalf("repeat sweep #%d = %d, %v, want 0", i+1, n, err)
		}
	}
	if count(containment.EventReviewOverdue) != 2 || count(containment.EventTenantReviewOverdue) != 1 {
		t.Fatal("a repeat sweep duplicated an event")
	}
	// NEVER releases or changes anything: still ENGAGED, same version, still blocking
	for _, c := range []struct {
		ctx context.Context
		le  string
	}{{tctx("tenant-a"), "le-1"}, {tctx("tenant-b"), "le-9"}} {
		if err := s.Check(c.ctx, c.le, containment.ClassVoteCast); !isContained(err) {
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
	if len(hist) == 0 || hist[len(hist)-1].Action != "REVIEW_OVERDUE" || hist[len(hist)-1].ActorID != containment.ReviewSweepActor {
		t.Fatalf("audit trail: %+v", hist)
	}
	thist, _ := s.TenantHistory(tctx("tenant-a"), twA.TenantSwitchID)
	if len(thist) == 0 || thist[len(thist)-1].Action != "REVIEW_OVERDUE" {
		t.Fatalf("tenant-wide audit trail: %+v", thist)
	}
	// the independent restore flow still works for an overdue switch, and a restored switch is never announced afterwards
	rv, err := s.Review(tctx("tenant-b"), swB.SwitchID, swB.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil {
		t.Fatalf("review of an overdue switch: %v", err)
	}
	if _, err := s.Restore(tctx("tenant-b"), swB.SwitchID, rv.RowVersion, "recon-1", as("restorer-1")); err != nil {
		t.Fatalf("restore of an overdue switch: %v", err)
	}
	engage(t, s, tctx("tenant-b"), "le-9", containment.ClassVoteCast)
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("a fresh switch inside its window was announced: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, late.Add(72*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("the new switch, once past its own deadline = %d %v, want 1", n, err)
	}
}

func TestF6_OverdueScanPoliciesMigration_DownUp(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	down := readMigration(t, "000016_containment_review_overdue_scan.down.sql")
	up := readMigration(t, "000016_containment_review_overdue_scan.up.sql")
	policies := func() int {
		return scalarInt(t, pool, `SELECT count(*) FROM pg_policies WHERE policyname IN ('legal_containment_switches_overdue_scan','legal_tenant_containment_overdue_scan')`)
	}
	if policies() != 2 {
		t.Fatalf("policies after up: %d", policies())
	}
	engage(t, s, tctx("tenant-a"), "le-1", containment.ClassVoteCast)
	for i := 0; i < 2; i++ { // down is idempotent and never touches data or blocks
		if _, err := pool.Exec(bg, down); err != nil {
			t.Fatalf("down #%d: %v", i+1, err)
		}
	}
	if policies() != 0 {
		t.Fatalf("policies after down: %d", policies())
	}
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassVoteCast); !isContained(err) {
		t.Fatalf("down released a block: %v", err)
	}
	for i := 0; i < 2; i++ { // up is idempotent
		if _, err := pool.Exec(bg, up); err != nil {
			t.Fatalf("up #%d: %v", i+1, err)
		}
	}
	if policies() != 2 {
		t.Fatalf("policies after re-up: %d", policies())
	}
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A sweep run is not a request: each RUN names one fresh correlation id (also the causation id) shared by every event it emits,
// the system actor marks the origin, strict A10 validation does not park the events for a missing correlation/causation, and the
// dedupe key never depends on the run id.
func TestF6_OverdueSweep_PerRunSystemCorrelation(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	engage(t, s, tctx("tenant-a"), "le-1", containment.ClassVoteCast)
	engage(t, s, tctx("tenant-b"), "le-9", containment.ClassVoteCast)
	tengage(t, s, "tenant-a")
	late := time.Now().Add(48 * time.Hour)
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 3 {
		t.Fatalf("run 1 = %d, %v", n, err)
	}
	type ev struct{ corr, actor, dedupe string }
	read := func(exclude string) []ev {
		rows, err := pool.Query(bg, `SELECT payload, correlation_id, actor_id, dedupe_key FROM outbox_events WHERE event_type IN ($1,$2) AND correlation_id <> $3`, containment.EventReviewOverdue, containment.EventTenantReviewOverdue, exclude)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []ev
		for rows.Next() {
			var raw []byte
			var e ev
			if err := rows.Scan(&raw, &e.corr, &e.actor, &e.dedupe); err != nil {
				t.Fatal(err)
			}
			if got := eventingenvelope.LookupString(raw, "correlation_id"); got != e.corr {
				t.Fatalf("payload correlation %q != row %q", got, e.corr)
			}
			if got := eventingenvelope.LookupString(raw, "causation_id"); got != e.corr {
				t.Fatalf("payload causation %q != correlation %q", got, e.corr)
			}
			v := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{})
			for _, m := range v.Missing {
				if strings.Contains(m, "correlation") || strings.Contains(m, "causation") {
					t.Fatalf("sweep event missing %s: %s", m, raw)
				}
			}
			out = append(out, e)
		}
		return out
	}
	run1 := read("")
	if len(run1) != 3 {
		t.Fatalf("run 1 events = %d", len(run1))
	}
	id1 := run1[0].corr
	if _, err := uuid.Parse(strings.TrimPrefix(id1, events.SystemRunPrefix)); err != nil || !strings.HasPrefix(id1, events.SystemRunPrefix) {
		t.Fatalf("run id is not system:run:<uuid>: %q", id1)
	}
	for _, e := range run1 {
		if e.corr != id1 || e.actor != containment.ReviewSweepActor || !strings.HasPrefix(e.actor, "system:") || !strings.HasPrefix(e.dedupe, "review-overdue:") || strings.Contains(e.dedupe, id1) {
			t.Fatalf("run 1 event: %+v (run id %s)", e, id1)
		}
	}
	// a repeat run announces nothing (dedupe holds across runs; the run id is not part of the key)
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
		t.Fatalf("repeat run = %d, %v", n, err)
	}
	// a second run with a new overdue switch carries a different id
	engage(t, s, tctx("tenant-c"), "le-5", containment.ClassVoteCast)
	engage(t, s, tctx("tenant-d"), "le-6", containment.ClassVoteCast)
	if n, err := s.SweepOverdueReviews(bg, late.Add(72*time.Hour), 100); err != nil || n != 2 {
		t.Fatalf("run 2 = %d, %v", n, err)
	}
	run2 := read(id1)
	if len(run2) != 2 || run2[0].corr == id1 || run2[0].corr != run2[1].corr {
		t.Fatalf("run 2 events: %+v (run 1 id %s)", run2, id1)
	}
}

// ---- Q7: optional repeat of the review-overdue alert -------------------------------------------------------------------------
// bucket = floor((now - expires_at) / interval); bucket 0 keeps the legacy dedupe key, bucket >= 1 is "<legacy>:<bucket>".

func overdueKeys(t *testing.T, pool *pgxpool.Pool, aggregateID string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT dedupe_key FROM outbox_events WHERE aggregate_id=$1 AND dedupe_key LIKE 'review-overdue:%' ORDER BY dedupe_key`, aggregateID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}

func sweepN(t *testing.T, s *containment.Store, now time.Time, want int, msg string) {
	t.Helper()
	if n, err := s.SweepOverdueReviews(context.Background(), now, 100); err != nil || n != want {
		t.Fatalf("%s: sweep announced %d (%v), want %d", msg, n, err, want)
	}
}

func TestQ7_RepeatIntervalUnset_AnnouncesOnce_PayloadUnchanged(t *testing.T) {
	s, pool := containmentStore(t)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassVoteCast)
	for _, d := range []time.Duration{time.Minute, 30 * time.Hour, 90 * 24 * time.Hour} {
		n := 0
		if d == time.Minute {
			n = 1
		}
		sweepN(t, s, sw.ExpiresAt.Add(d), n, "interval unset")
	}
	if k := overdueKeys(t, pool, sw.SwitchID); len(k) != 1 || k[0] != "review-overdue:"+sw.SwitchID {
		t.Fatalf("keys %v", k)
	}
	var payload string
	if err := pool.QueryRow(context.Background(), `SELECT payload::text FROM outbox_events WHERE aggregate_id=$1 AND dedupe_key LIKE 'review-overdue:%'`, sw.SwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, "review_overdue_repeat") {
		t.Fatalf("payload changed with repeat off: %s", payload)
	}
}

func TestQ7_RepeatsOncePerBucket_EntityAndTenantWide_NeverChangesSwitch(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	s.WithOverdueRepeatInterval(2 * time.Hour)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassVoteCast)
	tw := tengage(t, s, "tenant-b")
	rowOf := func() string {
		var a, b string
		if err := pool.QueryRow(bg, `SELECT (row_version, status, expires_at)::text FROM legal_containment_switches WHERE switch_id=$1`, sw.SwitchID).Scan(&a); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(bg, `SELECT (row_version, status, expires_at)::text FROM legal_tenant_containment WHERE tenant_switch_id=$1`, tw.TenantSwitchID).Scan(&b); err != nil {
			t.Fatal(err)
		}
		return a + "|" + b
	}
	before := rowOf()
	e, te := sw.ExpiresAt, tw.ExpiresAt
	// not yet overdue
	sweepN(t, s, e.Add(-time.Minute), 0, "before the deadline")
	// bucket 0 (legacy key), then many ticks in the same bucket announce nothing
	sweepN(t, s, e.Add(time.Minute), 1+boolInt(te.Before(e.Add(time.Minute))), "bucket 0")
	_ = te
	sweepN(t, s, e.Add(5*time.Minute), 0, "bucket 0, next tick")
	sweepN(t, s, e.Add(100*time.Minute), 0, "bucket 0, late in the bucket")
	first := overdueCount(t, pool)
	// bucket 1 and 2: once each
	sweepN(t, s, maxT(e, te).Add(2*time.Hour+time.Minute), 2, "bucket 1")
	sweepN(t, s, maxT(e, te).Add(3*time.Hour), 0, "bucket 1, next tick")
	sweepN(t, s, maxT(e, te).Add(4*time.Hour+time.Minute), 2, "bucket 2")
	sweepN(t, s, maxT(e, te).Add(4*time.Hour+30*time.Minute), 0, "bucket 2, next tick")
	if got := overdueCount(t, pool); got != first+4 {
		t.Fatalf("overdue events %d, want %d", got, first+4)
	}
	if k := overdueKeys(t, pool, sw.SwitchID); len(k) != 3 || k[0] != "review-overdue:"+sw.SwitchID ||
		k[1] != "review-overdue:"+sw.SwitchID+":1" || k[2] != "review-overdue:"+sw.SwitchID+":2" {
		t.Fatalf("entity keys %v", k)
	}
	if k := overdueKeys(t, pool, tw.TenantSwitchID); len(k) != 3 {
		t.Fatalf("tenant-wide keys %v", k)
	}
	// the payload carries the repeat count
	for _, want := range []string{`"review_overdue_repeat":0`, `"review_overdue_repeat":1`, `"review_overdue_repeat":2`} {
		if n := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE aggregate_id=$1 AND replace(payload::text,' ','') LIKE '%'||$2||'%'`, sw.SwitchID, want); n != 1 {
			t.Fatalf("%s found %d times in the entity events", want, n)
		}
	}
	// one audit row per announcement, and no unique index on audit rows blocks a repeat
	hist, _ := s.History(tctx("tenant-a"), sw.SwitchID)
	rows := 0
	for _, h := range hist {
		if h.Action == "REVIEW_OVERDUE" {
			rows++
		}
	}
	if rows != 3 {
		t.Fatalf("audit REVIEW_OVERDUE rows %d, want 3", rows)
	}
	if after := rowOf(); after != before {
		t.Fatalf("the repeat changed a switch:\n before %s\n after  %s", before, after)
	}
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassVoteCast); !isContained(err) {
		t.Fatalf("repeating released the switch: %v", err)
	}
}

func TestQ7_UpgradeDoesNotReannounceBucketZero_RestoredAndProposalsStop(t *testing.T) {
	s, pool := containmentStore(t)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassVoteCast)
	rest := engage(t, s, tctx("tenant-b"), "le-9", containment.ClassVoteCast)
	prop := propose(t, s, tctx("tenant-c"), "le-1", containment.ClassVoteCast)
	e := sw.ExpiresAt
	// announced before the repeat existed (legacy key)
	sweepN(t, s, e.Add(time.Minute), 2, "repeat off")
	// the repeat is switched on: still in bucket 0 -> not announced again
	s.WithOverdueRepeatInterval(time.Hour)
	sweepN(t, s, e.Add(10*time.Minute), 0, "upgrade, bucket 0")
	// a later bucket is announced once (only the current bucket, earlier ones are not back-filled)
	sweepN(t, s, e.Add(3*time.Hour+time.Minute), 2, "bucket 3")
	if k := overdueKeys(t, pool, sw.SwitchID); len(k) != 2 || k[1] != "review-overdue:"+sw.SwitchID+":3" {
		t.Fatalf("keys after upgrade %v", k)
	}
	// a restored switch stops being announced
	rv, err := s.Review(tctx("tenant-b"), rest.SwitchID, rest.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(tctx("tenant-b"), rest.SwitchID, rv.RowVersion, "recon-1", as("restorer-1")); err != nil {
		t.Fatal(err)
	}
	sweepN(t, s, e.Add(4*time.Hour+time.Minute), 1, "bucket 4: only the still-engaged switch")
	if k := overdueKeys(t, pool, rest.SwitchID); len(k) != 2 {
		t.Fatalf("restored switch keys %v (bucket 0 and 3 only)", k)
	}
	// a cancelled proposal is never announced
	if _, err := s.Cancel(tctx("tenant-c"), prop.SwitchID, prop.RowVersion, as("canceller-1")); err != nil {
		t.Fatal(err)
	}
	sweepN(t, s, e.Add(9*time.Hour), 1, "bucket 9: only the engaged switch")
	if k := overdueKeys(t, pool, prop.SwitchID); len(k) != 0 {
		t.Fatalf("cancelled proposal announced: %v", k)
	}
}

func overdueCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%'`)
}

func maxT(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
