package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/events"
)

// The review-overdue and review-due-soon sweeps page through ALL matching switches with keyset pagination
// (expires_at, id, tenant_id). Before the fix both read "ORDER BY expires_at LIMIT 500" per kind, so switch 501 onward was never
// announced. The page size is the sweeps' last argument (500 in production), so these tests shrink it; one test uses the real size.

// pagingExpiry is the shared deadline of the seeded switches (a fixed instant so many rows tie on expires_at).
func pagingExpiry() time.Time { return time.Now().Add(24 * time.Hour).Truncate(time.Second) }

// seedEntitySwitches inserts n ENGAGED per-entity switches for tenant, ids <prefix>-00001.., with expires_at = base + (g mod
// spread) seconds (spread 1 = every switch has the identical deadline), then moves them to status (ENGAGED, CANCELLED, RESTORED).
func seedEntitySwitches(t *testing.T, pool *pgxpool.Pool, tenant, prefix string, n, spread int, base time.Time, status string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, purpose, requested_by, expires_at)
		SELECT $1 || '-' || lpad(g::text, 5, '0'), $2, 'le-' || $1 || '-' || g, 'SHARE_FILING_CERTIFICATION', 'seeded paging test switch', 'req-1',
		       $3::timestamptz + (g % $4::int) * interval '1 second'
		FROM generate_series(1, $5::int) g`, prefix, tenant, base, spread, n); err != nil {
		t.Fatalf("seed insert: %v", err)
	}
	var upd string
	switch status {
	case "ENGAGED":
		upd = `status='ENGAGED', approved_by='appr-1', approved_at=now()`
	case "CANCELLED":
		upd = `status='CANCELLED'`
	case "RESTORED":
		upd = `status='ENGAGED', approved_by='appr-1', approved_at=now()`
	default:
		t.Fatalf("status %s", status)
	}
	if _, err := tx.Exec(ctx, `UPDATE legal_containment_switches SET `+upd+` WHERE tenant_id=$1 AND switch_id LIKE $2`, tenant, prefix+"-%"); err != nil {
		t.Fatalf("seed update: %v", err)
	}
	if status == "RESTORED" {
		if _, err := tx.Exec(ctx, `UPDATE legal_containment_switches SET status='RESTORED', evidence_ref='ev-1', review_ref='rv-1', reviewed_by='rev-1', reviewed_at=now(),
			reconciliation_ref='rc-1', restored_by='rst-1', restored_at=now() WHERE tenant_id=$1 AND switch_id LIKE $2`, tenant, prefix+"-%"); err != nil {
			t.Fatalf("seed restore: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// seedTenantSwitches inserts one tenant-wide switch for each of n tenants (<prefix>-00001..; one open switch per tenant).
func seedTenantSwitches(t *testing.T, pool *pgxpool.Pool, prefix string, n, spread int, base time.Time, status string) {
	t.Helper()
	ctx := context.Background()
	for g := 1; g <= n; g++ {
		tenant := fmt.Sprintf("%s-%05d", prefix, g)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, incident_ref, purpose, requested_by, expires_at)
			VALUES ($1, $2, 'inc-1', 'seeded paging test switch', 'req-1', $3::timestamptz + ($4::int * interval '1 second'))`,
			"tw-"+tenant, tenant, base, g%spread); err != nil {
			t.Fatalf("seed tenant insert: %v", err)
		}
		upd := `status='ENGAGED', approved_by='appr-1', approved_at=now()`
		if status == "CANCELLED" {
			upd = `status='CANCELLED'`
		}
		if _, err := tx.Exec(ctx, `UPDATE legal_tenant_containment SET `+upd+` WHERE tenant_id=$1`, tenant); err != nil {
			t.Fatalf("seed tenant update: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func switchesSnapshot(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var a, b *string
	if err := pool.QueryRow(context.Background(), `SELECT
		(SELECT md5(string_agg(row(x.*)::text, '|' ORDER BY switch_id, tenant_id)) FROM legal_containment_switches x),
		(SELECT md5(string_agg(row(x.*)::text, '|' ORDER BY tenant_switch_id, tenant_id)) FROM legal_tenant_containment x)`).Scan(&a, &b); err != nil {
		t.Fatal(err)
	}
	s := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	return s(a) + "/" + s(b)
}

// outboxKeys returns dedupe_key -> number of rows for one event type.
func outboxKeys(t *testing.T, pool *pgxpool.Pool, eventType string) map[string]int {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT dedupe_key, count(*) FROM outbox_events WHERE event_type=$1 GROUP BY dedupe_key`, eventType)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatal(err)
		}
		out[k] = n
	}
	return out
}

func requireKeysExactlyOnce(t *testing.T, got map[string]int, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d distinct dedupe keys, want %d", len(got), len(want))
	}
	for _, k := range want {
		if got[k] != 1 {
			t.Fatalf("key %s appears %d times, want exactly 1", k, got[k])
		}
	}
}

func requireOneRunCorrelation(t *testing.T, pool *pgxpool.Pool, wantRows int) string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT DISTINCT correlation_id FROM outbox_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c)
	}
	if len(ids) != 1 || !strings.HasPrefix(ids[0], events.SystemRunPrefix) {
		t.Fatalf("one run must carry exactly one system:run correlation id across all pages, got %v", ids)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events`).Scan(&n); err != nil || n != wantRows {
		t.Fatalf("outbox rows = %d (%v), want %d", n, err, wantRows)
	}
	return ids[0]
}

func ids(prefix string, n int) []string {
	out := make([]string, 0, n)
	for g := 1; g <= n; g++ {
		out = append(out, fmt.Sprintf("%s-%05d", prefix, g))
	}
	return out
}

func overdueKeysFor(ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = "review-overdue:" + id
	}
	return out
}

const (
	pgEntityA, pgEntityB, pgTenantWide = 23, 19, 13 // 42 live entity switches over two tenants, 13 tenant-wide
	pgSmallPage                        = 5
)

func seedPagingFixture(t *testing.T, pool *pgxpool.Pool, base time.Time) {
	t.Helper()
	// spread 1: every switch of tenant pg-a ties on expires_at (a tie spanning several pages); spread 3 for pg-b (ties straddling page boundaries)
	seedEntitySwitches(t, pool, "pg-a", "swa", pgEntityA, 1, base, "ENGAGED")
	seedEntitySwitches(t, pool, "pg-b", "swb", pgEntityB, 3, base, "ENGAGED")
	seedEntitySwitches(t, pool, "pg-a", "can", 7, 2, base, "CANCELLED")
	seedEntitySwitches(t, pool, "pg-b", "rst", 6, 2, base, "RESTORED")
	seedTenantSwitches(t, pool, "tw", pgTenantWide, 4, base, "ENGAGED")
	seedTenantSwitches(t, pool, "twc", 6, 2, base, "CANCELLED")
}

func TestPaging_Overdue_AllSwitchesAnnouncedOnce_AcrossPages(t *testing.T) {
	events.SetResidencyRegion("test-region")
	_, pool := containmentStore(t)
	bg := context.Background()
	s := containment.NewStore(pool)
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	base := pagingExpiry()
	seedPagingFixture(t, pool, base)
	before := switchesSnapshot(t, pool)
	var auditBefore int
	_ = pool.QueryRow(bg, `SELECT (SELECT count(*) FROM legal_containment_audit)+(SELECT count(*) FROM legal_tenant_containment_audit)`).Scan(&auditBefore)

	now := base.Add(48 * time.Hour)
	want := pgEntityA + pgEntityB + pgTenantWide
	n, err := s.SweepOverdueReviews(bg, now, pgSmallPage)
	if err != nil || n != want {
		t.Fatalf("announced %d (%v), want %d: every switch, including those beyond the first page", n, err, want)
	}
	requireKeysExactlyOnce(t, outboxKeys(t, pool, containment.EventReviewOverdue), append(overdueKeysFor(ids("swa", pgEntityA)), overdueKeysFor(ids("swb", pgEntityB))...))
	var twIDs []string
	for _, tn := range ids("tw", pgTenantWide) {
		twIDs = append(twIDs, "tw-"+tn)
	}
	requireKeysExactlyOnce(t, outboxKeys(t, pool, containment.EventTenantReviewOverdue), overdueKeysFor(twIDs))
	requireOneRunCorrelation(t, pool, want) // restored/cancelled switches produced no row: the total is exactly want
	// each announced switch has exactly one audit row, none for the cancelled/restored ones
	var auditRows int
	if err := pool.QueryRow(bg, `SELECT (SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_OVERDUE')+(SELECT count(*) FROM legal_tenant_containment_audit WHERE action='REVIEW_OVERDUE')`).Scan(&auditRows); err != nil || auditRows != want {
		t.Fatalf("REVIEW_OVERDUE audit rows = %d (%v), want %d", auditRows, err, want)
	}
	if after := switchesSnapshot(t, pool); after != before {
		t.Fatal("the sweep changed a switch")
	}

	// idempotent: a second run (default mode) announces nothing
	if n, err := s.SweepOverdueReviews(bg, now.Add(time.Hour), pgSmallPage); err != nil || n != 0 {
		t.Fatalf("second run = %d, %v, want 0", n, err)
	}
	// a page size that divides the total exactly, and larger than the total, behave the same (no extra/empty-page effects)
	for _, ps := range []int{1, want, want + 1, 0} {
		if n, err := s.SweepOverdueReviews(bg, now.Add(time.Hour), ps); err != nil || n != 0 {
			t.Fatalf("page size %d: %d, %v, want 0", ps, n, err)
		}
	}
}

func TestPaging_Overdue_FewerThanAPageIsUnchanged(t *testing.T) {
	events.SetResidencyRegion("test-region")
	_, pool := containmentStore(t)
	bg := context.Background()
	s := containment.NewStore(pool)
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	base := pagingExpiry()
	seedEntitySwitches(t, pool, "pg-a", "swa", 4, 2, base, "ENGAGED")
	seedTenantSwitches(t, pool, "tw", 2, 2, base, "ENGAGED")
	if n, err := s.SweepOverdueReviews(bg, base.Add(time.Hour), 500); err != nil || n != 6 {
		t.Fatalf("announced %d, %v, want 6", n, err)
	}
	requireOneRunCorrelation(t, pool, 6)
}

func TestPaging_Overdue_RepeatOncePerBucket_AcrossPages(t *testing.T) {
	events.SetResidencyRegion("test-region")
	_, pool := containmentStore(t)
	bg := context.Background()
	rs := containment.NewStore(pool).WithOverdueRepeatInterval(2 * time.Hour)
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	base := pagingExpiry()
	seedPagingFixture(t, pool, base)
	before := switchesSnapshot(t, pool)
	total := pgEntityA + pgEntityB + pgTenantWide

	steps := []struct {
		off  time.Duration
		want int
	}{
		{10 * time.Second, total},                  // bucket 0 for every switch (offsets are at most 3s)
		{30 * time.Minute, 0},                      // same bucket: nothing, however many pages are rescanned
		{2*time.Hour + 10*time.Second, total},      // bucket 1
		{2*time.Hour + 20*time.Minute, 0},          // same bucket
		{4*time.Hour + 10*time.Second, total},      // bucket 2
		{4*time.Hour + 20*time.Minute, 0},
	}
	for i, st := range steps {
		if n, err := rs.SweepOverdueReviews(bg, base.Add(st.off), pgSmallPage); err != nil || n != st.want {
			t.Fatalf("step %d (+%v): announced %d (%v), want %d", i, st.off, n, err, st.want)
		}
	}
	// every switch has exactly one alert per bucket 0,1,2 (legacy key, :1, :2)
	for _, kind := range []struct {
		et  string
		ids []string
	}{
		{containment.EventReviewOverdue, append(ids("swa", pgEntityA), ids("swb", pgEntityB)...)},
		{containment.EventTenantReviewOverdue, func() []string {
			var o []string
			for _, tn := range ids("tw", pgTenantWide) {
				o = append(o, "tw-"+tn)
			}
			return o
		}()},
	} {
		var want []string
		for _, id := range kind.ids {
			want = append(want, "review-overdue:"+id, "review-overdue:"+id+":1", "review-overdue:"+id+":2")
		}
		requireKeysExactlyOnce(t, outboxKeys(t, pool, kind.et), want)
	}
	if after := switchesSnapshot(t, pool); after != before {
		t.Fatal("the repeating sweep changed a switch")
	}
}

func TestPaging_Overdue_RunsHaveOwnCorrelation_PagesShareOne(t *testing.T) {
	events.SetResidencyRegion("test-region")
	_, pool := containmentStore(t)
	bg := context.Background()
	rs := containment.NewStore(pool).WithOverdueRepeatInterval(time.Hour)
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	base := pagingExpiry()
	seedEntitySwitches(t, pool, "pg-a", "swa", 17, 1, base, "ENGAGED")
	for run, off := range []time.Duration{time.Minute, time.Hour + time.Minute} {
		if n, err := rs.SweepOverdueReviews(bg, base.Add(off), 4); err != nil || n != 17 {
			t.Fatalf("run %d: %d, %v", run, n, err)
		}
	}
	var runs, perRunMin int
	if err := pool.QueryRow(bg, `SELECT count(*), min(c) FROM (SELECT correlation_id, count(*) c FROM outbox_events GROUP BY 1) x`).Scan(&runs, &perRunMin); err != nil {
		t.Fatal(err)
	}
	if runs != 2 || perRunMin != 17 {
		t.Fatalf("want 2 correlation ids (one per run) of 17 events each, got %d ids, min %d events", runs, perRunMin)
	}
}

func TestPaging_DueSoon_AllSwitchesAnnouncedOnce_AcrossPages(t *testing.T) {
	events.SetResidencyRegion("test-region")
	_, pool := containmentStore(t)
	bg := context.Background()
	s := containment.NewStore(pool)
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	base := pagingExpiry()
	seedPagingFixture(t, pool, base)
	before := switchesSnapshot(t, pool)
	want := pgEntityA + pgEntityB + pgTenantWide

	now := base.Add(-30 * time.Minute)
	n, err := s.SweepDueSoonReviews(bg, now, time.Hour, pgSmallPage)
	if err != nil || n != want {
		t.Fatalf("announced %d (%v), want %d", n, err, want)
	}
	keys := func(et string) map[string]int { return outboxKeys(t, pool, et) }
	entity, tenantWide := keys(containment.EventReviewDueSoon), keys(containment.EventTenantReviewDueSoon)
	if len(entity) != pgEntityA+pgEntityB || len(tenantWide) != pgTenantWide {
		t.Fatalf("distinct keys: entity %d tenant-wide %d", len(entity), len(tenantWide))
	}
	for k, c := range entity {
		if c != 1 || !strings.HasPrefix(k, "review-due-soon:sw") {
			t.Fatalf("entity key %s x%d (cancelled/restored switches must not appear)", k, c)
		}
	}
	for k, c := range tenantWide {
		if c != 1 || !strings.HasPrefix(k, "review-due-soon:tw-tw-") {
			t.Fatalf("tenant-wide key %s x%d", k, c)
		}
	}
	requireOneRunCorrelation(t, pool, want)
	var auditRows int
	if err := pool.QueryRow(bg, `SELECT (SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_DUE_SOON')+(SELECT count(*) FROM legal_tenant_containment_audit WHERE action='REVIEW_DUE_SOON')`).Scan(&auditRows); err != nil || auditRows != want {
		t.Fatalf("REVIEW_DUE_SOON audit rows = %d (%v), want %d", auditRows, err, want)
	}
	if after := switchesSnapshot(t, pool); after != before {
		t.Fatal("the due-soon sweep changed a switch")
	}
	for _, ps := range []int{pgSmallPage, 1, want, 0} {
		if n, err := s.SweepDueSoonReviews(bg, now.Add(time.Minute), time.Hour, ps); err != nil || n != 0 {
			t.Fatalf("repeat run (page %d) = %d, %v, want 0", ps, n, err)
		}
	}
	// the overdue sweep, at a time when nothing is overdue yet, takes none of these
	if n, err := s.SweepOverdueReviews(bg, now, pgSmallPage); err != nil || n != 0 {
		t.Fatalf("overdue sweep before the deadline = %d, %v", n, err)
	}
}

func TestPaging_DueSoon_FewerThanAPageIsUnchanged(t *testing.T) {
	events.SetResidencyRegion("test-region")
	_, pool := containmentStore(t)
	bg := context.Background()
	s := containment.NewStore(pool)
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	base := pagingExpiry()
	seedEntitySwitches(t, pool, "pg-a", "swa", 3, 2, base, "ENGAGED")
	seedTenantSwitches(t, pool, "tw", 2, 2, base, "ENGAGED")
	if n, err := s.SweepDueSoonReviews(bg, base.Add(-10*time.Minute), time.Hour, 500); err != nil || n != 5 {
		t.Fatalf("announced %d, %v, want 5", n, err)
	}
	requireOneRunCorrelation(t, pool, 5)
}

// One test at the production page size: more than two full pages (500) of switches, all announced exactly once.
func TestPaging_Overdue_RealPageSize_AllAnnounced(t *testing.T) {
	if testing.Short() {
		t.Skip("real page size run skipped in -short")
	}
	events.SetResidencyRegion("test-region")
	_, pool := containmentStore(t)
	bg := context.Background()
	s := containment.NewStore(pool)
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	base := pagingExpiry()
	const total = 1203 // 2 full pages + 203; the expiry spread puts ties across the 500 and 1000 boundaries
	seedEntitySwitches(t, pool, "pg-a", "big", total, 7, base, "ENGAGED")
	n, err := s.SweepOverdueReviews(bg, base.Add(time.Hour), containment.DefaultScanPageSize)
	if err != nil || n != total {
		t.Fatalf("announced %d (%v), want %d", n, err, total)
	}
	if containment.DefaultScanPageSize != 500 {
		t.Fatalf("production page size changed to %d", containment.DefaultScanPageSize)
	}
	requireKeysExactlyOnce(t, outboxKeys(t, pool, containment.EventReviewOverdue), overdueKeysFor(ids("big", total)))
	requireOneRunCorrelation(t, pool, total)
	if n, err := s.SweepOverdueReviews(bg, base.Add(2*time.Hour), 0); err != nil || n != 0 { // 0 = default page size
		t.Fatalf("second run = %d, %v", n, err)
	}
}
