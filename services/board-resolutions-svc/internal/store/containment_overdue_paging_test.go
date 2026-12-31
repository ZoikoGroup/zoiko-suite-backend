package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The review-overdue sweep pages through ALL overdue switches in one run (keyset on expires_at, tenant, id). The page size is
// the sweep's limit argument, so these tests shrink it to keep the data small, and one test runs at the real size (500).
//
// Switches are seeded straight into the tables (a superuser test connection): inserted PROPOSED, then moved to ENGAGED, then
// (for some) CANCELLED / RESTORED, all inside what the guard trigger allows. Deadlines are in the future of the seed and the
// sweep is given a later "now", exactly as the other F6 tests do. expires_at is shared by groups of `group` switches so that
// identical deadlines straddle page boundaries.

const seedAnchor = `date_trunc('second', now())`

// seedEntitySwitches seeds n per-entity switches sw-00000.. . i%10==0 ends CANCELLED, i%10==1 RESTORED, the rest ENGAGED.
// It returns how many ended ENGAGED.
func seedEntitySwitches(t *testing.T, pool *pgxpool.Pool, n, group int) int {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, purpose, requested_by, requested_at, expires_at)
SELECT 'sw-'||lpad(i::text,5,'0'), 'pt-'||(i %% 5), 'le-'||i, CASE WHEN i %% 2 = 0 THEN 'VOTE_CAST' ELSE 'VOTING_INITIATION' END,
       'seeded for the paging test', 'req', %[1]s, %[1]s + interval '1 day' + ((i/%[2]d) * interval '1 second')
FROM generate_series(0,%[3]d) AS i`, seedAnchor, group, n-1)); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE legal_containment_switches SET status='CANCELLED' WHERE substr(switch_id,4)::int % 10 = 0`,
		`UPDATE legal_containment_switches SET status='ENGAGED', approved_by='appr', approved_at=now() WHERE substr(switch_id,4)::int % 10 <> 0`,
		`UPDATE legal_containment_switches SET status='RESTORED', evidence_ref='e', review_ref='r', reviewed_by='rev', reviewed_at=now(),
		   reconciliation_ref='x', restored_by='rst', restored_at=now() WHERE substr(switch_id,4)::int % 10 = 1`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return scalarInt(t, pool, `SELECT count(*) FROM legal_containment_switches WHERE status='ENGAGED'`)
}

// seedTenantWideSwitches seeds n tenant-wide switches, one per tenant (only one open per tenant), all ENGAGED.
func seedTenantWideSwitches(t *testing.T, pool *pgxpool.Pool, n, group int) int {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, incident_ref, purpose, requested_by, requested_at, expires_at)
SELECT 'tw-'||lpad(i::text,5,'0'), 'tw-tenant-'||i, 'INC-1', 'seeded for the paging test', 'req', %[1]s,
       %[1]s + interval '1 day' + ((i/%[2]d) * interval '1 second')
FROM generate_series(0,%[3]d) AS i`, seedAnchor, group, n-1)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE legal_tenant_containment SET status='ENGAGED', approved_by='appr', approved_at=now()`); err != nil {
		t.Fatal(err)
	}
	return n
}

// fingerprint is a hash of every switch row, to prove the sweep changed nothing.
func switchFingerprint(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var a, b string
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `SELECT coalesce(md5(string_agg(x::text, '|' ORDER BY switch_id, tenant_id)),'') FROM legal_containment_switches x`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT coalesce(md5(string_agg(x::text, '|' ORDER BY tenant_switch_id, tenant_id)),'') FROM legal_tenant_containment x`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return a + b
}

func overdueEventCount(t *testing.T, pool *pgxpool.Pool) (rows, aggregates int) {
	t.Helper()
	return scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%'`),
		scalarInt(t, pool, `SELECT count(distinct aggregate_id) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%'`)
}

func TestF6_Paging_AllOverdueAnnouncedOnce_AcrossPages_TiesStraddlePageBoundaries(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	engaged := seedEntitySwitches(t, pool, 1000, 37) // groups of 37 identical deadlines, page size 120: ties straddle boundaries
	wide := seedTenantWideSwitches(t, pool, 300, 37)
	want := engaged + wide
	if engaged != 800 {
		t.Fatalf("seeded %d engaged entity switches, want 800", engaged)
	}
	before := switchFingerprint(t, pool)
	late := time.Now().Add(72 * time.Hour)

	n, err := s.SweepOverdueReviews(bg, late, 120)
	if err != nil || n != want {
		t.Fatalf("sweep announced %d (%v), want %d", n, err, want)
	}
	rows, aggs := overdueEventCount(t, pool)
	if rows != want || aggs != want {
		t.Fatalf("outbox has %d overdue rows over %d switches, want exactly %d (each once)", rows, aggs, want)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_OVERDUE'`); got != engaged {
		t.Fatalf("entity audit rows %d, want %d", got, engaged)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM legal_tenant_containment_audit WHERE action='REVIEW_OVERDUE'`); got != wide {
		t.Fatalf("tenant-wide audit rows %d, want %d", got, wide)
	}
	// cancelled and restored switches are never announced
	if got := scalarInt(t, pool, `SELECT count(*) FROM outbox_events o JOIN legal_containment_switches w ON w.switch_id=o.aggregate_id
		WHERE o.dedupe_key LIKE 'review-overdue:%' AND w.status <> 'ENGAGED'`); got != 0 {
		t.Fatalf("%d cancelled/restored switches were announced", got)
	}
	// one correlation id for the whole run, however many pages
	if got := scalarInt(t, pool, `SELECT count(distinct correlation_id) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%'`); got != 1 {
		t.Fatalf("%d correlation ids in one run, want 1", got)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%' AND correlation_id LIKE 'system:run:%'`); got != want {
		t.Fatalf("only %d events carry a system:run: correlation id, want %d", got, want)
	}
	if switchFingerprint(t, pool) != before {
		t.Fatal("the sweep changed a switch")
	}
	// a second run announces nothing and writes nothing
	if n, err := s.SweepOverdueReviews(bg, late, 120); err != nil || n != 0 {
		t.Fatalf("second sweep announced %d (%v), want 0", n, err)
	}
	if rows2, _ := overdueEventCount(t, pool); rows2 != want {
		t.Fatalf("second sweep wrote events: %d, want %d", rows2, want)
	}
	if switchFingerprint(t, pool) != before {
		t.Fatal("a repeat sweep changed a switch")
	}
}

func TestF6_Paging_BeforeDeadlineAndSmallSetsUnchanged(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	engaged := seedEntitySwitches(t, pool, 30, 4)
	if n, err := s.SweepOverdueReviews(bg, time.Now(), 5); err != nil || n != 0 {
		t.Fatalf("before the deadline: %d, %v", n, err)
	}
	// exactly one full page and a page boundary on an exact multiple: the empty trailing page must end the loop
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(72*time.Hour), engaged); err != nil || n != engaged {
		t.Fatalf("page size == row count: %d, %v, want %d", n, err, engaged)
	}
	if rows, _ := overdueEventCount(t, pool); rows != engaged {
		t.Fatalf("rows %d, want %d", rows, engaged)
	}
}

func TestQ7_Paging_RepeatOn_EachSwitchOncePerBucket(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	s.WithOverdueRepeatInterval(time.Hour)
	engaged := seedEntitySwitches(t, pool, 400, 37)
	wide := seedTenantWideSwitches(t, pool, 150, 37)
	want := engaged + wide
	before := switchFingerprint(t, pool)
	now := time.Now().Add(72*time.Hour + 30*time.Minute) // mid-bucket, so +1m stays in the same bucket

	if n, err := s.SweepOverdueReviews(bg, now, 64); err != nil || n != want {
		t.Fatalf("first sweep %d (%v), want %d", n, err, want)
	}
	// same bucket again: nothing new
	if n, err := s.SweepOverdueReviews(bg, now.Add(time.Minute), 64); err != nil || n != 0 {
		t.Fatalf("same bucket sweep %d (%v), want 0", n, err)
	}
	if rows, aggs := overdueEventCount(t, pool); rows != want || aggs != want {
		t.Fatalf("after bucket 1: %d rows / %d switches, want %d each", rows, aggs, want)
	}
	// one interval later every switch is in its next bucket: exactly one more alert each
	if n, err := s.SweepOverdueReviews(bg, now.Add(time.Hour), 64); err != nil || n != want {
		t.Fatalf("next bucket sweep %d (%v), want %d", n, err, want)
	}
	if rows, aggs := overdueEventCount(t, pool); rows != 2*want || aggs != want {
		t.Fatalf("after bucket 2: %d rows / %d switches, want %d / %d", rows, aggs, 2*want, want)
	}
	if got := scalarInt(t, pool, `SELECT count(*) FROM (SELECT aggregate_id FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%' GROUP BY aggregate_id HAVING count(*) <> 2) x`); got != 0 {
		t.Fatalf("%d switches do not have exactly two alerts", got)
	}
	// one correlation id per RUN: three runs wrote events, so three ids
	if got := scalarInt(t, pool, `SELECT count(distinct correlation_id) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%'`); got != 2 {
		t.Fatalf("%d correlation ids across two writing runs, want 2", got)
	}
	if switchFingerprint(t, pool) != before {
		t.Fatal("the sweep changed a switch")
	}
}

// At the real page size (500): 1100 per-entity switches (three pages, ties across the boundaries) plus tenant-wide ones.
func TestF6_Paging_RealPageSize500(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	s, pool := containmentStore(t)
	engaged := seedEntitySwitches(t, pool, 1400, 37) // 1120 ENGAGED
	wide := seedTenantWideSwitches(t, pool, 520, 37)
	want := engaged + wide
	before := switchFingerprint(t, pool)
	n, err := s.SweepOverdueReviews(context.Background(), time.Now().Add(72*time.Hour), 500)
	if err != nil || n != want {
		t.Fatalf("sweep announced %d (%v), want %d", n, err, want)
	}
	if rows, aggs := overdueEventCount(t, pool); rows != want || aggs != want {
		t.Fatalf("%d rows / %d switches, want %d each", rows, aggs, want)
	}
	if got := scalarInt(t, pool, `SELECT count(distinct correlation_id) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%'`); got != 1 {
		t.Fatalf("%d correlation ids, want 1", got)
	}
	if switchFingerprint(t, pool) != before {
		t.Fatal("the sweep changed a switch")
	}
}

// Page size 1 is the sharpest check that the keyset cursor moves strictly past the last row: a cursor that repeated it would
// never advance. The sweep runs under a deadline so a regression fails instead of hanging.
func TestF6_Paging_PageSizeOne_CursorAdvances(t *testing.T) {
	s, pool := containmentStore(t)
	engaged := seedEntitySwitches(t, pool, 12, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	n, err := s.SweepOverdueReviews(ctx, time.Now().Add(72*time.Hour), 1)
	if err != nil || n != engaged {
		t.Fatalf("page size 1: announced %d (%v), want %d", n, err, engaged)
	}
	if rows, aggs := overdueEventCount(t, pool); rows != engaged || aggs != engaged {
		t.Fatalf("outbox has %d rows over %d switches, want %d each once", rows, aggs, engaged)
	}
}
