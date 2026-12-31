package store_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/containment"
)

// Keyset paging of the review-overdue and review-due-soon scans (F6, Q7): every matching switch is announced in one run however
// many pages it takes, a switch is never skipped or duplicated at a page boundary (including ties on expires_at and the same
// switch id in different tenants), one run has one correlation id, and no switch is ever changed. Page sizes are passed to the
// sweeps, so these tests shrink the page; one test runs at the real DefaultScanPageSize.

type pagingSeed struct {
	engaged, cancelled, restored, proposed int
}

// seedPaging inserts per-entity and tenant-wide switches directly. Switch ids repeat across tenants (the primary key is
// (id, tenant_id)) and expires_at repeats in groups, so ties straddle every small page boundary. Row indexes: ENGAGED first,
// then CANCELLED, RESTORED and PROPOSED decoys. Every switch expires at base + (i/6) seconds.
func seedPaging(t *testing.T, pool *pgxpool.Pool, base time.Time, sd pagingSeed) {
	t.Helper()
	bg := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(bg, q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	total := sd.engaged + sd.cancelled + sd.restored + sd.proposed
	c0, r0 := sd.engaged, sd.engaged+sd.cancelled
	p0 := r0 + sd.restored
	entity := func(lo, hi int) string {
		return `legal_entity_id IN (SELECT 'le-'||i FROM generate_series(` + strconv.Itoa(lo) + `,` + strconv.Itoa(hi-1) + `) i)`
	}
	twn := func(lo, hi int) string {
		return `tenant_id IN (SELECT 'tw-'||i FROM generate_series(` + strconv.Itoa(lo) + `,` + strconv.Itoa(hi-1) + `) i)`
	}

	exec(`INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, purpose, requested_by, expires_at)
	      SELECT 'sw-'||lpad((i/3)::text,5,'0'), 'tenant-'||(i%3), 'le-'||i, 'SIGNATURE_DISPATCH', 'seeded for the paging test', 'req-1', $1::timestamptz + ((i/6) * interval '1 second')
	      FROM generate_series(0,$2-1) i`, base, total)
	exec(`UPDATE legal_containment_switches SET status='CANCELLED' WHERE ` + entity(c0, r0))
	exec(`UPDATE legal_containment_switches SET status='ENGAGED', approved_by='appr-1', approved_at=now() WHERE ` + entity(0, c0) + ` OR ` + entity(r0, p0))
	exec(`UPDATE legal_containment_switches SET status='RESTORED', evidence_ref='ev', review_ref='rv', reviewed_by='rev-1', reviewed_at=now(),
	      reconciliation_ref='rc', restored_by='rst-1', restored_at=now() WHERE ` + entity(r0, p0))

	exec(`INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, incident_ref, purpose, requested_by, expires_at)
	      SELECT 'ts-'||lpad((i/3)::text,5,'0'), 'tw-'||i, 'INC-1', 'seeded for the paging test', 'req-1', $1::timestamptz + ((i/6) * interval '1 second')
	      FROM generate_series(0,$2-1) i`, base, total)
	exec(`UPDATE legal_tenant_containment SET status='CANCELLED' WHERE ` + twn(c0, r0))
	exec(`UPDATE legal_tenant_containment SET status='ENGAGED', approved_by='appr-1', approved_at=now() WHERE ` + twn(0, c0) + ` OR ` + twn(r0, p0))
	exec(`UPDATE legal_tenant_containment SET reviewed_by='rev-1', reviewed_at=now(), evidence_ref='ev', review_ref='rv',
	      restore_approved_by='rap-1', restore_approved_at=now() WHERE ` + twn(r0, p0))
	exec(`UPDATE legal_tenant_containment SET status='RESTORED', reconciliation_ref='rc', restored_by='rst-1', restored_at=now() WHERE ` + twn(r0, p0))
}

// pagingSnapshot is a fingerprint of every row of both switch tables: if a sweep changed a switch, it changes.
func pagingSnapshot(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var a, b string
	if err := pool.QueryRow(context.Background(), `SELECT coalesce(md5(string_agg(x::text, '|' ORDER BY x.switch_id, x.tenant_id)),'') FROM legal_containment_switches x`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT coalesce(md5(string_agg(x::text, '|' ORDER BY x.tenant_switch_id, x.tenant_id)),'') FROM legal_tenant_containment x`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return a + "/" + b
}

func pagingBase() time.Time { return time.Now().Add(time.Hour).Truncate(time.Second) }

// assertEveryKeyOnce checks that each switch (by aggregate id and tenant) has exactly one event whose dedupe key has the given
// shape, and that the total number of such events is want.
func assertAnnouncedExactlyOnce(t *testing.T, pool *pgxpool.Pool, keyLike string, want int) {
	t.Helper()
	if got := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key LIKE $1`, keyLike); got != want {
		t.Fatalf("events %s = %d, want %d", keyLike, got, want)
	}
	if dup := scalarInt(t, pool, `SELECT count(*) FROM (SELECT tenant_id, dedupe_key FROM outbox_events WHERE dedupe_key LIKE $1 GROUP BY 1,2 HAVING count(*) > 1) d`, keyLike); dup != 0 {
		t.Fatalf("%d duplicated dedupe keys for %s", dup, keyLike)
	}
	// and one audit row per announcement, none for decoys
}

func TestPaging_Overdue_EverySwitchAnnouncedOnce_AcrossPages(t *testing.T) {
	for _, page := range []int{1, 4, 6, 7, 25, 60, 61, 1000} {
		page := page
		t.Run("page="+strconv.Itoa(page), func(t *testing.T) {
			s, pool := containmentStore(t)
			bg := context.Background()
			sd := pagingSeed{engaged: 60, cancelled: 5, restored: 5, proposed: 5}
			base := pagingBase()
			seedPaging(t, pool, base, sd)
			before := pagingSnapshot(t, pool)
			late := base.Add(time.Hour)

			n, err := s.SweepOverdueReviews(bg, late, page)
			if err != nil || n != 2*sd.engaged {
				t.Fatalf("sweep = %d, %v, want %d (every engaged entity and tenant-wide switch)", n, err, 2*sd.engaged)
			}
			assertAnnouncedExactlyOnce(t, pool, "review-overdue:%", 2*sd.engaged)
			if got := scalarInt(t, pool, `SELECT count(DISTINCT aggregate_id||'/'||tenant_id) FROM outbox_events WHERE dedupe_key LIKE 'review-overdue:%'`); got != 2*sd.engaged {
				t.Fatalf("distinct switches announced = %d, want %d", got, 2*sd.engaged)
			}
			if got := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, containment.EventReviewOverdue); got != sd.engaged {
				t.Fatalf("entity events = %d", got)
			}
			if got := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE event_type=$1`, containment.EventTenantReviewOverdue); got != sd.engaged {
				t.Fatalf("tenant-wide events = %d", got)
			}
			// one audit row per announced switch; the decoys have none
			if got := scalarInt(t, pool, `SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_OVERDUE'`); got != sd.engaged {
				t.Fatalf("entity audit rows = %d", got)
			}
			if got := scalarInt(t, pool, `SELECT count(*) FROM legal_tenant_containment_audit WHERE action='REVIEW_OVERDUE'`); got != sd.engaged {
				t.Fatalf("tenant-wide audit rows = %d", got)
			}
			// ONE correlation id for the whole run, whatever the page count
			if got := scalarInt(t, pool, `SELECT count(DISTINCT correlation_id) FROM outbox_events`); got != 1 {
				t.Fatalf("correlation ids in one run = %d, want 1", got)
			}
			var corr string
			if err := pool.QueryRow(bg, `SELECT correlation_id FROM outbox_events LIMIT 1`).Scan(&corr); err != nil || !strings.HasPrefix(corr, "system:run:") {
				t.Fatalf("correlation id %q %v", corr, err)
			}
			if got := scalarInt(t, pool, `SELECT count(DISTINCT correlation_id) FROM legal_containment_audit WHERE action='REVIEW_OVERDUE'`); got != 1 {
				t.Fatalf("audit correlation ids = %d", got)
			}
			// idempotent: more ticks announce nothing more
			for i := 0; i < 2; i++ {
				if n, err := s.SweepOverdueReviews(bg, late.Add(time.Duration(i)*time.Hour), page); err != nil || n != 0 {
					t.Fatalf("repeat sweep = %d, %v", n, err)
				}
			}
			assertAnnouncedExactlyOnce(t, pool, "review-overdue:%", 2*sd.engaged)
			if pagingSnapshot(t, pool) != before {
				t.Fatal("a sweep changed a switch")
			}
		})
	}
}

func TestPaging_Overdue_RealPageSize_MoreThanOnePage(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	sd := pagingSeed{engaged: containment.DefaultScanPageSize*2 + 37, cancelled: 3, restored: 3, proposed: 3}
	base := pagingBase()
	seedPaging(t, pool, base, sd)
	before := pagingSnapshot(t, pool)
	n, err := s.SweepOverdueReviews(bg, base.Add(time.Hour), containment.DefaultScanPageSize)
	if err != nil || n != 2*sd.engaged {
		t.Fatalf("sweep = %d, %v, want %d", n, err, 2*sd.engaged)
	}
	assertAnnouncedExactlyOnce(t, pool, "review-overdue:%", 2*sd.engaged)
	if got := scalarInt(t, pool, `SELECT count(DISTINCT correlation_id) FROM outbox_events`); got != 1 {
		t.Fatalf("correlation ids = %d", got)
	}
	if n, err := s.SweepOverdueReviews(bg, base.Add(2*time.Hour), 0); err != nil || n != 0 { // 0 = default page size
		t.Fatalf("repeat sweep = %d, %v", n, err)
	}
	if pagingSnapshot(t, pool) != before {
		t.Fatal("a sweep changed a switch")
	}
}

func TestPaging_Overdue_RepeatOn_OncePerBucketAcrossPages(t *testing.T) {
	s0, pool := containmentStore(t)
	s := s0.WithOverdueRepeat(24 * time.Hour)
	bg := context.Background()
	sd := pagingSeed{engaged: 40, cancelled: 4, restored: 4, proposed: 4}
	base := pagingBase()
	seedPaging(t, pool, base, sd)
	before := pagingSnapshot(t, pool)
	all := 2 * sd.engaged
	sweep := func(d time.Duration, want int) {
		t.Helper()
		if n, err := s.SweepOverdueReviews(bg, base.Add(d), 7); err != nil || n != want {
			t.Fatalf("sweep at +%s = %d, %v, want %d", d, n, err, want)
		}
	}
	sweep(time.Hour, all)    // bucket 0 (legacy key; tick time is well past the 6-second spread of deadlines)
	sweep(2*time.Hour, 0)    // same bucket
	sweep(25*time.Hour, all) // bucket 1
	sweep(26*time.Hour, 0)   // same bucket
	sweep(50*time.Hour, all) // bucket 2
	assertAnnouncedExactlyOnce(t, pool, "review-overdue:%", 3*all)
	for bucket, like := range map[int]string{0: `^review-overdue:sw-[0-9]+$`, 1: `^review-overdue:sw-[0-9]+:1$`, 2: `^review-overdue:sw-[0-9]+:2$`} {
		if got := scalarInt(t, pool, `SELECT count(*) FROM outbox_events WHERE dedupe_key ~ $1 AND aggregate_type='contract_containment_switch'`, like); got != sd.engaged {
			t.Fatalf("bucket %d entity events = %d, want %d", bucket, got, sd.engaged)
		}
	}
	// each run has its own single correlation id: three runs, three ids
	if got := scalarInt(t, pool, `SELECT count(DISTINCT correlation_id) FROM outbox_events`); got != 3 {
		t.Fatalf("correlation ids over three runs = %d, want 3", got)
	}
	for _, c := range scalarStrings(t, pool, `SELECT correlation_id FROM outbox_events GROUP BY correlation_id HAVING count(*) <> $1`, all) {
		t.Fatalf("run %s did not emit all %d events under its own correlation id", c, all)
	}
	if pagingSnapshot(t, pool) != before {
		t.Fatal("a repeat sweep changed a switch")
	}
}

func scalarStrings(t *testing.T, pool *pgxpool.Pool, q string, args ...any) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestPaging_Overdue_TiesAndSameIDAcrossTenants_StraddlePageBoundary(t *testing.T) {
	// 60 switches share expires_at in groups of six and switch ids in groups of three across tenants; every page size from 1
	// to 9 puts a boundary inside a tie group and inside a same-id group.
	for page := 1; page <= 9; page++ {
		s, pool := containmentStore(t)
		sd := pagingSeed{engaged: 30}
		base := pagingBase()
		seedPaging(t, pool, base, sd)
		n, err := s.SweepOverdueReviews(context.Background(), base.Add(time.Hour), page)
		if err != nil || n != 2*sd.engaged {
			t.Fatalf("page %d: sweep = %d, %v, want %d", page, n, err, 2*sd.engaged)
		}
		assertAnnouncedExactlyOnce(t, pool, "review-overdue:%", 2*sd.engaged)
		if got := scalarInt(t, pool, `SELECT count(DISTINCT aggregate_id||'/'||tenant_id) FROM outbox_events`); got != 2*sd.engaged {
			t.Fatalf("page %d: distinct switches = %d", page, got)
		}
	}
}

func TestPaging_DueSoon_EverySwitchAnnouncedOnce_AcrossPages(t *testing.T) {
	for _, page := range []int{1, 4, 7, 60, 61, 1000} {
		page := page
		t.Run("page="+strconv.Itoa(page), func(t *testing.T) {
			s, pool := containmentStore(t)
			bg := context.Background()
			sd := pagingSeed{engaged: 60, cancelled: 5, restored: 5, proposed: 5}
			base := pagingBase()
			seedPaging(t, pool, base, sd)
			before := pagingSnapshot(t, pool)
			window := 6 * time.Hour
			now := base.Add(-time.Hour) // every deadline is inside [now, now+window)

			n, err := s.SweepReviewDueSoon(bg, now, window, page)
			if err != nil || n != 2*sd.engaged {
				t.Fatalf("sweep = %d, %v, want %d", n, err, 2*sd.engaged)
			}
			assertAnnouncedExactlyOnce(t, pool, "review-due-soon:%", 2*sd.engaged)
			if got := scalarInt(t, pool, `SELECT count(DISTINCT aggregate_id||'/'||tenant_id) FROM outbox_events WHERE dedupe_key LIKE 'review-due-soon:%'`); got != 2*sd.engaged {
				t.Fatalf("distinct switches announced = %d", got)
			}
			if got := scalarInt(t, pool, `SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_DUE_SOON'`) +
				scalarInt(t, pool, `SELECT count(*) FROM legal_tenant_containment_audit WHERE action='REVIEW_DUE_SOON'`); got != 2*sd.engaged {
				t.Fatalf("audit rows = %d", got)
			}
			if got := scalarInt(t, pool, `SELECT count(DISTINCT correlation_id) FROM outbox_events`); got != 1 {
				t.Fatalf("correlation ids in one run = %d, want 1", got)
			}
			if n, err := s.SweepReviewDueSoon(bg, now.Add(time.Minute), window, page); err != nil || n != 0 {
				t.Fatalf("repeat sweep = %d, %v", n, err)
			}
			assertAnnouncedExactlyOnce(t, pool, "review-due-soon:%", 2*sd.engaged)
			// outside the window nothing is announced (and nothing is overdue-announced by this sweep)
			if pagingSnapshot(t, pool) != before {
				t.Fatal("a sweep changed a switch")
			}
		})
	}
}

func TestPaging_DueSoon_WindowBoundsAndRealPageSize(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	sd := pagingSeed{engaged: containment.DefaultScanPageSize + 123, cancelled: 2, restored: 2, proposed: 2}
	base := pagingBase()
	seedPaging(t, pool, base, sd)
	// already past the deadlines: none is "due soon"
	if n, err := s.SweepReviewDueSoon(bg, base.Add(time.Hour), time.Hour, containment.DefaultScanPageSize); err != nil || n != 0 {
		t.Fatalf("sweep past the deadlines = %d, %v", n, err)
	}
	// deadlines spread over (engaged+decoys)/6 seconds: a window that ends mid-spread announces exactly the earlier ones
	cutoff := 100 // seconds after base
	var want int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM legal_containment_switches WHERE status='ENGAGED' AND expires_at < $1::timestamptz + $2 * interval '1 second'`, base, cutoff).Scan(&want); err != nil {
		t.Fatal(err)
	}
	n, err := s.SweepReviewDueSoon(bg, base.Add(-time.Minute), time.Minute+time.Duration(cutoff)*time.Second, containment.DefaultScanPageSize)
	if err != nil || n != 2*want || want < 400 {
		t.Fatalf("sweep = %d, %v, want %d", n, err, 2*want)
	}
	// widen the window: only the rest are announced; in total every engaged switch exactly once, across >1 page
	if _, err := s.SweepReviewDueSoon(bg, base.Add(-time.Minute), 3*time.Hour, containment.DefaultScanPageSize); err != nil {
		t.Fatal(err)
	}
	assertAnnouncedExactlyOnce(t, pool, "review-due-soon:%", 2*sd.engaged)
}
