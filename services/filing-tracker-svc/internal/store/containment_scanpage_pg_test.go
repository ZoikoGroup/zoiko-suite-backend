package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/filing-tracker-svc/internal/containment"
)

// The review sweeps page through ALL matching switches with a keyset cursor (expires_at, tenant_id, id) instead of reading
// only the first page. These tests shrink the page size so a handful of switches spans many pages, and one test uses the real
// page size. Rows are seeded in bulk by SQL (the guard trigger only lets an insert start PROPOSED, so they are then engaged by
// an UPDATE); switch ids repeat across tenants and expires_at is shared by groups of switches that straddle page boundaries.

type pagedSeed struct {
	entity, wide int // ENGAGED switches seeded of each kind
	group        int // switches sharing one expires_at
	restored     int // ENGAGED per-entity switches then restored through the API (never announced)
}

const seedPurpose = "paged sweep test switch"

// seedPaged inserts the switches. Expiries are base + (i/group) seconds, so every group of `group` switches is identical.
// It also adds CANCELLED and PROPOSED switches (never announced). Per-entity ids repeat across three tenants.
func seedPaged(t *testing.T, pool *pgxpool.Pool, s *containment.Store, base time.Time, sd pagedSeed) {
	t.Helper()
	bg := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(bg, sql, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, sql)
		}
	}
	// ENGAGED per-entity: ids 'sw-<i/3>' in tenants 't<i%3>', so the same switch_id exists in different tenants
	exec(`INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, status, purpose, requested_by, expires_at)
		SELECT 'sw-'||(i/3), 't'||(i%3), 'le-'||i, 'PERMIT_EVIDENCE_VERIFICATION', 'PROPOSED', $4, 'req', $1::timestamptz + (i/$2) * interval '1 second'
		FROM generate_series(0, $3::int - 1) i`, base, sd.group, sd.entity, seedPurpose)
	// CANCELLED and still-PROPOSED switches that must never be announced
	exec(`INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, status, purpose, requested_by, expires_at)
		SELECT 'x-'||i, 't0', 'lx-'||i, 'PERMIT_EVIDENCE_VERIFICATION', 'PROPOSED', $2, 'req', $1::timestamptz + i * interval '1 second'
		FROM generate_series(0, 5) i`, base, seedPurpose)
	exec(`UPDATE legal_containment_switches SET status='ENGAGED', approved_by='appr', approved_at=now() WHERE switch_id LIKE 'sw-%'`)
	exec(`UPDATE legal_containment_switches SET status='CANCELLED' WHERE switch_id LIKE 'x-%' AND switch_id IN ('x-0','x-1','x-2')`)
	// tenant-wide: one open switch per tenant
	exec(`INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, status, incident_ref, purpose, requested_by, expires_at)
		SELECT 'tw-'||i, 'tw'||i, 'PROPOSED', 'inc-'||i, $4, 'req', $1::timestamptz + (i/$2) * interval '1 second'
		FROM generate_series(0, $3::int - 1) i`, base, sd.group, sd.wide, seedPurpose)
	exec(`INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, status, incident_ref, purpose, requested_by, expires_at)
		SELECT 'twx-'||i, 'twx'||i, 'PROPOSED', 'inc', $2, 'req', $1::timestamptz + i * interval '1 second'
		FROM generate_series(0, 3) i`, base, seedPurpose)
	exec(`UPDATE legal_tenant_containment SET status='ENGAGED', approved_by='appr', approved_at=now() WHERE tenant_switch_id LIKE 'tw-%'`)
	exec(`UPDATE legal_tenant_containment SET status='CANCELLED' WHERE tenant_switch_id IN ('twx-0','twx-1')`)
	// restored through the real flow: never announced afterwards
	for i := 0; i < sd.restored; i++ {
		tenant := "t" + string(rune('0'+i%3))
		id := "sw-" + string(rune('0'+i/3))
		rv, err := s.Review(ctxTenant(tenant), id, 2, "ev-1", "rev-1", ctActor("reviewer-1"))
		if err != nil {
			t.Fatalf("review %s/%s: %v", tenant, id, err)
		}
		if _, err := s.Restore(ctxTenant(tenant), id, rv.RowVersion, "recon-1", ctActor("restorer-1")); err != nil {
			t.Fatalf("restore %s/%s: %v", tenant, id, err)
		}
	}
}

func scanCount(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return n
}

func snapshotTables(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var a, b string
	for table, dst := range map[string]*string{"legal_containment_switches": &a, "legal_tenant_containment": &b} {
		if err := pool.QueryRow(context.Background(), `SELECT COALESCE(string_agg(x::text, '|' ORDER BY x::text), '') FROM `+table+` x`).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	return a + "###" + b
}

type sweepKind struct {
	name, action, evSw, evTw string
	run                      func(s *containment.Store, now time.Time) (int, error)
}

var (
	kindOverdue = sweepKind{"overdue", "REVIEW_OVERDUE", containment.EventReviewOverdue, containment.EventTenantReviewOverdue,
		func(s *containment.Store, now time.Time) (int, error) {
			return s.SweepOverdueReviews(context.Background(), now, 0)
		}}
	kindDueSoon = sweepKind{"due-soon", "REVIEW_DUE_SOON", containment.EventReviewDueSoon, containment.EventTenantReviewDueSoon,
		func(s *containment.Store, now time.Time) (int, error) {
			return s.SweepDueSoonReviews(context.Background(), now, 100*time.Hour, 0)
		}}
)

// assertEveryEngagedAnnounced checks that every ENGAGED switch has exactly `perSwitch` audit rows of the action and that no
// switch in another state has any; and that audit rows, events and announced switches agree.
func assertEveryEngagedAnnounced(t *testing.T, pool *pgxpool.Pool, k sweepKind, perSwitch int) (entity, wide int) {
	t.Helper()
	entity = scanCount(t, pool, `SELECT count(*) FROM legal_containment_switches WHERE status='ENGAGED'`)
	wide = scanCount(t, pool, `SELECT count(*) FROM legal_tenant_containment WHERE status='ENGAGED'`)
	if n := scanCount(t, pool, `SELECT count(*) FROM legal_containment_switches s WHERE status='ENGAGED' AND (SELECT count(*) FROM legal_containment_audit a WHERE a.tenant_id=s.tenant_id AND a.switch_id=s.switch_id AND a.action=$1) <> $2`, k.action, perSwitch); n != 0 {
		t.Fatalf("%d engaged switches do not have exactly %d %s rows (skipped or duplicated)", n, perSwitch, k.action)
	}
	if n := scanCount(t, pool, `SELECT count(*) FROM legal_tenant_containment s WHERE status='ENGAGED' AND (SELECT count(*) FROM legal_tenant_containment_audit a WHERE a.tenant_id=s.tenant_id AND a.tenant_switch_id=s.tenant_switch_id AND a.action=$1) <> $2`, k.action, perSwitch); n != 0 {
		t.Fatalf("%d engaged tenant-wide switches do not have exactly %d %s rows", n, perSwitch, k.action)
	}
	if n := scanCount(t, pool, `SELECT count(*) FROM legal_containment_audit a WHERE a.action=$1 AND NOT EXISTS (SELECT 1 FROM legal_containment_switches s WHERE s.tenant_id=a.tenant_id AND s.switch_id=a.switch_id AND s.status='ENGAGED')`, k.action); n != 0 {
		t.Fatalf("%d %s rows for switches that are not ENGAGED (restored, cancelled or proposed)", n, k.action)
	}
	if n := scanCount(t, pool, `SELECT count(*) FROM legal_tenant_containment_audit a WHERE a.action=$1 AND NOT EXISTS (SELECT 1 FROM legal_tenant_containment s WHERE s.tenant_id=a.tenant_id AND s.tenant_switch_id=a.tenant_switch_id AND s.status='ENGAGED')`, k.action); n != 0 {
		t.Fatalf("%d tenant-wide %s rows for switches that are not ENGAGED", n, k.action)
	}
	if n := scanCount(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, k.evSw); n != entity*perSwitch {
		t.Fatalf("%d %s events, want %d", n, k.evSw, entity*perSwitch)
	}
	if n := scanCount(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, k.evTw); n != wide*perSwitch {
		t.Fatalf("%d %s events, want %d", n, k.evTw, wide*perSwitch)
	}
	return entity, wide
}

func assertOneRunCorrelation(t *testing.T, pool *pgxpool.Pool, k sweepKind, runs int) {
	t.Helper()
	var n int
	var any string
	if err := pool.QueryRow(context.Background(), `SELECT count(DISTINCT payload->>'correlationid'), COALESCE(min(payload->>'correlationid'),'') FROM outbox_events WHERE event_type IN ($1,$2)`, k.evSw, k.evTw).Scan(&n, &any); err != nil {
		t.Fatal(err)
	}
	if n != runs || !strings.HasPrefix(any, "system:run:") {
		t.Fatalf("%d distinct correlation ids over the events (want %d, one per run), e.g. %q", n, runs, any)
	}
}

func testPagedSweep(t *testing.T, k sweepKind, pageSize int, sd pagedSeed) {
	s, pool := containmentStore(t)
	defer containment.SetReviewScanPageSize(pageSize)()
	base := time.Now().Add(24 * time.Hour)
	sweepNow := time.Now().Add(40 * 24 * time.Hour) // overdue: every seeded switch is past its deadline
	if k.name == "due-soon" {
		base = time.Now().Add(2 * time.Hour)
		sweepNow = time.Now() // window 100h covers every seeded switch
	}
	seedPaged(t, pool, s, base, sd)
	before := snapshotTables(t, pool)
	engaged := scanCount(t, pool, `SELECT count(*) FROM legal_containment_switches WHERE status='ENGAGED'`) +
		scanCount(t, pool, `SELECT count(*) FROM legal_tenant_containment WHERE status='ENGAGED'`)
	if engaged != sd.entity-sd.restored+sd.wide {
		t.Fatalf("seed: %d engaged, want %d", engaged, sd.entity-sd.restored+sd.wide)
	}
	before = snapshotTables(t, pool)

	n, err := k.run(s, sweepNow)
	if err != nil || n != engaged {
		t.Fatalf("%s sweep announced %d (%v), want every engaged switch = %d", k.name, n, err, engaged)
	}
	assertEveryEngagedAnnounced(t, pool, k, 1)
	assertOneRunCorrelation(t, pool, k, 1)
	if after := snapshotTables(t, pool); after != before {
		t.Fatal("the sweep changed a switch")
	}
	// a second run announces nothing and emits nothing new
	if n, err := k.run(s, sweepNow); err != nil || n != 0 {
		t.Fatalf("second run = %d, %v, want 0", n, err)
	}
	assertEveryEngagedAnnounced(t, pool, k, 1)
	assertOneRunCorrelation(t, pool, k, 1)
}

// 47 + 23 switches in pages of 10, groups of 7 sharing an expires_at (boundaries fall inside groups), 3 restored.
func TestPagedSweep_Overdue_AllSwitchesAnnouncedOnce(t *testing.T) {
	testPagedSweep(t, kindOverdue, 10, pagedSeed{entity: 47, wide: 23, group: 7, restored: 3})
}

func TestPagedSweep_DueSoon_AllSwitchesAnnouncedOnce(t *testing.T) {
	testPagedSweep(t, kindDueSoon, 10, pagedSeed{entity: 47, wide: 23, group: 7, restored: 3})
}

// A page size that divides the data exactly (the last page is full and the next is empty) and page size 1.
func TestPagedSweep_ExactMultipleAndPageOfOne(t *testing.T) {
	testPagedSweep(t, kindOverdue, 10, pagedSeed{entity: 30, wide: 20, group: 5})
	testPagedSweep(t, kindDueSoon, 1, pagedSeed{entity: 9, wide: 4, group: 3})
}

// All switches share one expires_at (so only tenant_id/id order them) and the page boundary is inside that single group.
func TestPagedSweep_AllIdenticalExpiry(t *testing.T) {
	testPagedSweep(t, kindOverdue, 4, pagedSeed{entity: 25, wide: 9, group: 1000})
	testPagedSweep(t, kindDueSoon, 4, pagedSeed{entity: 25, wide: 9, group: 1000})
}

// With repeat on, every switch gets its bucket alert exactly once per bucket, across pages.
func TestPagedSweep_OverdueRepeat_OncePerBucket(t *testing.T) {
	s, pool := containmentStore(t)
	s.WithOverdueRepeatInterval(time.Hour)
	defer containment.SetReviewScanPageSize(10)()
	k := kindOverdue
	base := time.Now().Add(24 * time.Hour)
	seedPaged(t, pool, s, base, pagedSeed{entity: 47, wide: 23, group: 7, restored: 3})
	before := snapshotTables(t, pool)
	engaged := scanCount(t, pool, `SELECT count(*) FROM legal_containment_switches WHERE status='ENGAGED'`) +
		scanCount(t, pool, `SELECT count(*) FROM legal_tenant_containment WHERE status='ENGAGED'`)

	nowA := base.Add(2*time.Hour + 30*time.Minute) // bucket 2 for every switch (expiries spread over a few seconds)
	if n, err := k.run(s, nowA); err != nil || n != engaged {
		t.Fatalf("bucket 2 run = %d, %v, want %d", n, err, engaged)
	}
	assertEveryEngagedAnnounced(t, pool, k, 1)
	if n, err := k.run(s, nowA.Add(10*time.Minute)); err != nil || n != 0 { // same bucket: nothing
		t.Fatalf("same-bucket rerun = %d, %v, want 0", n, err)
	}
	if n, err := k.run(s, nowA.Add(time.Hour)); err != nil || n != engaged { // next bucket: all again, once
		t.Fatalf("bucket 3 run = %d, %v, want %d", n, err, engaged)
	}
	if n, err := k.run(s, nowA.Add(time.Hour+5*time.Minute)); err != nil || n != 0 {
		t.Fatalf("bucket 3 rerun = %d, %v, want 0", n, err)
	}
	assertEveryEngagedAnnounced(t, pool, k, 2)
	assertOneRunCorrelation(t, pool, k, 2) // two announcing runs, one id each (the no-op reruns emit nothing)
	if snapshotTables(t, pool) != before {
		t.Fatal("a repeat sweep changed a switch")
	}
	// the detail of a repeat row is unchanged: bucket 2 and 3 only
	if n := scanCount(t, pool, `SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_OVERDUE' AND (detail->>'bucket')::int NOT IN (2,3)`); n != 0 {
		t.Fatalf("%d audit rows carry an unexpected bucket", n)
	}
}

// A restore between runs (after the first run announced the first pages) is honoured: the restored switch is not announced
// and a cancelled/proposed one never is. Also: the legacy per-kind cap still bounds a run.
func TestPagedSweep_LimitCapStillBoundsARun(t *testing.T) {
	s, pool := containmentStore(t)
	defer containment.SetReviewScanPageSize(4)()
	base := time.Now().Add(24 * time.Hour)
	seedPaged(t, pool, s, base, pagedSeed{entity: 20, wide: 10, group: 3})
	now := time.Now().Add(40 * 24 * time.Hour)
	// cap 6 per kind (not a multiple of the page size 4): 6 + 6 announced, the next run continues with the rest
	if n, err := s.SweepOverdueReviews(context.Background(), now, 6); err != nil || n != 12 {
		t.Fatalf("capped run = %d, %v, want 12", n, err)
	}
	total := 12
	for i := 0; i < 10 && total < 30; i++ {
		n, err := s.SweepOverdueReviews(context.Background(), now, 6)
		if err != nil {
			t.Fatal(err)
		}
		total += n
	}
	if total != 30 {
		t.Fatalf("capped runs announced %d in total, want 30", total)
	}
	assertEveryEngagedAnnounced(t, pool, kindOverdue, 1)
}

// The real page size (500) with more than two pages of per-entity switches and more than one of tenant-wide.
func TestPagedSweep_RealPageSize(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds more than 1000 switches")
	}
	if containment.DefaultReviewScanPageSize != 500 {
		t.Fatal("the page size is meant to be 500")
	}
	testPagedSweep(t, kindOverdue, containment.DefaultReviewScanPageSize, pagedSeed{entity: 1203, wide: 601, group: 7, restored: 2})
	testPagedSweep(t, kindDueSoon, containment.DefaultReviewScanPageSize, pagedSeed{entity: 1203, wide: 601, group: 7, restored: 2})
}
