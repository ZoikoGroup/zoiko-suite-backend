package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/obligation-tracking-svc/internal/containment"
)

// The review-overdue and review-due-soon sweeps page through ALL matching switches with keyset pagination
// (ORDER BY expires_at, tenant_id, id). The page size is the last argument of the sweep calls, so these tests shrink it (5, 1, 7...)
// to seed a few dozen switches instead of thousands; one test uses the real size (0 = DefaultSweepPageSize = 500).

// pagingBase is the common anchor of every seeded deadline: a whole second, a day ahead, so the table CHECKs hold.
func pagingBase(t *testing.T, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var b time.Time
	if err := pool.QueryRow(context.Background(), `SELECT date_trunc('second', now()) + interval '1 day'`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return b
}

// seedEngagedEntity inserts n ENGAGED per-entity switches over three tenants. Switches come in groups of `group` sharing
// the very same expires_at (so a page boundary falls inside a group); the switch id repeats across tenants (it is only unique
// per tenant). Returns the (tenant, id) keys.
func seedEngagedEntity(t *testing.T, pool *pgxpool.Pool, base time.Time, n, group int) [][2]string {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, purpose, requested_by, expires_at)
		SELECT 'sw-' || lpad((i/3)::text, 5, '0'), 'pt-' || (i%3), 'le-' || i, 'DISPUTE_FINALIZATION', 'seeded for paging tests', 'req', $1::timestamptz + (i/$3) * interval '1 minute'
		FROM generate_series(0, $2-1) AS i`, base, n, group); err != nil {
		t.Fatalf("seed entity switches: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE legal_containment_switches SET status='ENGAGED', approved_by='appr', approved_at=now() WHERE tenant_id LIKE 'pt-%'`); err != nil {
		t.Fatalf("engage seeded switches: %v", err)
	}
	var keys [][2]string
	rows, err := pool.Query(ctx, `SELECT tenant_id, switch_id FROM legal_containment_switches WHERE tenant_id LIKE 'pt-%' ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k [2]string
		if err := rows.Scan(&k[0], &k[1]); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

// seedEngagedTenantWide inserts n ENGAGED tenant-wide switches (one per tenant), in groups sharing an expires_at.
func seedEngagedTenantWide(t *testing.T, pool *pgxpool.Pool, base time.Time, n, group int) [][2]string {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, incident_ref, purpose, requested_by, expires_at)
		SELECT 'tws-' || lpad(i::text, 5, '0'), 'tw-' || i, 'INC-1', 'seeded for paging tests', 'req', $1::timestamptz + (i/$3) * interval '1 minute'
		FROM generate_series(0, $2-1) AS i`, base, n, group); err != nil {
		t.Fatalf("seed tenant-wide switches: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE legal_tenant_containment SET status='ENGAGED', approved_by='appr', approved_at=now() WHERE tenant_id LIKE 'tw-%'`); err != nil {
		t.Fatalf("engage seeded tenant-wide switches: %v", err)
	}
	var keys [][2]string
	rows, err := pool.Query(ctx, `SELECT tenant_id, tenant_switch_id FROM legal_tenant_containment WHERE tenant_id LIKE 'tw-%' ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k [2]string
		if err := rows.Scan(&k[0], &k[1]); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

// seedNeverAnnounced adds three switches the sweeps must skip: one PROPOSED, one CANCELLED, one RESTORED (all expired/in window).
func seedNeverAnnounced(t *testing.T, pool *pgxpool.Pool, base time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, purpose, requested_by, expires_at)
		SELECT 'x-' || s, 'px-' || s, 'le-x', 'DISPUTE_FINALIZATION', 'seeded for paging tests', 'req', $1::timestamptz FROM unnest(ARRAY['proposed','cancelled','restored']) AS s`, base); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE legal_containment_switches SET status='CANCELLED' WHERE tenant_id='px-cancelled'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE legal_containment_switches SET status='ENGAGED', approved_by='appr', approved_at=now() WHERE tenant_id='px-restored'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE legal_containment_switches SET status='RESTORED', evidence_ref='e', review_ref='r', reviewed_by='rev', reviewed_at=now(),
		reconciliation_ref='c', restored_by='rst', restored_at=now() WHERE tenant_id='px-restored'`); err != nil {
		t.Fatalf("restore seeded switch: %v", err)
	}
}

// tableFingerprint is a hash of every row of both switch tables: it must not change across a sweep.
func tableFingerprint(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var a, b string
	if err := pool.QueryRow(context.Background(), `SELECT coalesce(md5(string_agg(x::text, '|' ORDER BY tenant_id, switch_id)), '') FROM legal_containment_switches x`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT coalesce(md5(string_agg(x::text, '|' ORDER BY tenant_id, tenant_switch_id)), '') FROM legal_tenant_containment x`).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return a + b
}

// eventKeys returns "tenant|aggregate|dedupe_key" -> count for the given event types, plus the distinct correlation ids.
func eventKeys(t *testing.T, pool *pgxpool.Pool, types ...string) (map[string]int, map[string]bool) {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT tenant_id, aggregate_id, dedupe_key, correlation_id FROM outbox_events WHERE event_type = ANY($1)`, types)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out, corr := map[string]int{}, map[string]bool{}
	for rows.Next() {
		var ten, agg, dk, c string
		if err := rows.Scan(&ten, &agg, &dk, &c); err != nil {
			t.Fatal(err)
		}
		out[ten+"|"+agg+"|"+dk]++
		corr[c] = true
	}
	return out, corr
}

func overdueTypes() []string {
	return []string{containment.EventReviewOverdue, containment.EventTenantReviewOverdue}
}
func dueSoonTypes() []string {
	return []string{containment.EventReviewDueSoon, containment.EventTenantReviewDueSoon}
}

func wantOneEach(t *testing.T, got map[string]int, keys [][2]string, dedupe func(id string) string, why string) {
	t.Helper()
	if len(got) != len(keys) {
		t.Fatalf("%s: %d distinct events, want %d", why, len(got), len(keys))
	}
	for _, k := range keys {
		ek := k[0] + "|" + k[1] + "|" + dedupe(k[1])
		if got[ek] != 1 {
			t.Fatalf("%s: %s announced %d times, want exactly once", why, ek, got[ek])
		}
	}
}

func TestPaging_Overdue_AllSwitchesAnnouncedOnce_AcrossPageSizes(t *testing.T) {
	// 23 entity switches in groups of 7 sharing an expires_at (boundaries at 5, 1, 7 fall inside groups), 12 tenant-wide.
	for _, page := range []int{1, 5, 7, 12, 23, 35, 100} {
		t.Run(fmt.Sprintf("page=%d", page), func(t *testing.T) {
			s, pool := containmentStore(t)
			_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events`)
			base := pagingBase(t, pool)
			ents := seedEngagedEntity(t, pool, base, 23, 7)
			tws := seedEngagedTenantWide(t, pool, base, 12, 5)
			seedNeverAnnounced(t, pool, base)
			before := tableFingerprint(t, pool)
			now := base.Add(48 * time.Hour)

			n, err := s.SweepOverdueReviews(context.Background(), now, page)
			if err != nil || n != len(ents)+len(tws) {
				t.Fatalf("sweep = %d, %v, want %d", n, err, len(ents)+len(tws))
			}
			got, corr := eventKeys(t, pool, overdueTypes()...)
			id := func(id string) string { return "review-overdue:" + id }
			wantOneEach(t, got, append(append([][2]string{}, ents...), tws...), id, "first run")
			if len(corr) != 1 {
				t.Fatalf("one run must carry ONE correlation id, got %d: %v", len(corr), corr)
			}
			for c := range corr {
				if !strings.HasPrefix(c, "system:run:") {
					t.Fatalf("correlation id %q", c)
				}
			}
			if n, err := s.SweepOverdueReviews(context.Background(), now, page); err != nil || n != 0 {
				t.Fatalf("second run = %d, %v, want 0", n, err)
			}
			if got2, _ := eventKeys(t, pool, overdueTypes()...); len(got2) != len(got) {
				t.Fatalf("second run added events: %d -> %d", len(got), len(got2))
			}
			if after := tableFingerprint(t, pool); after != before {
				t.Fatal("the sweep changed a switch")
			}
			if c := scalarInt(t, pool, `SELECT count(*) FROM legal_containment_audit WHERE action='REVIEW_OVERDUE'`); c != len(ents) {
				t.Fatalf("entity audit rows = %d, want %d", c, len(ents))
			}
		})
	}
}

func TestPaging_Overdue_RealPageSize_MoreThan500(t *testing.T) {
	if containment.DefaultSweepPageSize != 500 {
		t.Fatalf("page size %d", containment.DefaultSweepPageSize)
	}
	if testing.Short() {
		t.Skip("seeds 1100 switches")
	}
	s, pool := containmentStore(t)
	_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events`)
	base := pagingBase(t, pool)
	// 1100 per-entity switches (groups of 40 share an expires_at, so the 500 boundary splits a group) + 600 tenant-wide
	ents := seedEngagedEntity(t, pool, base, 1100, 40)
	tws := seedEngagedTenantWide(t, pool, base, 600, 40)
	before := tableFingerprint(t, pool)
	n, err := s.SweepOverdueReviews(context.Background(), base.Add(48*time.Hour), 0)
	if err != nil || n != 1700 {
		t.Fatalf("sweep = %d, %v, want 1700", n, err)
	}
	got, corr := eventKeys(t, pool, overdueTypes()...)
	wantOneEach(t, got, append(append([][2]string{}, ents...), tws...), func(id string) string { return "review-overdue:" + id }, "real page size")
	if len(corr) != 1 {
		t.Fatalf("correlation ids %d", len(corr))
	}
	if tableFingerprint(t, pool) != before {
		t.Fatal("the sweep changed a switch")
	}
}

func TestPaging_Overdue_RepeatOn_OneAlertPerBucket(t *testing.T) {
	s, pool := containmentStore(t)
	_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events`)
	rep := s.WithReviewOverdueRepeat(6 * time.Hour)
	base := pagingBase(t, pool)
	ents := seedEngagedEntity(t, pool, base, 23, 7)
	tws := seedEngagedTenantWide(t, pool, base, 12, 5)
	all := append(append([][2]string{}, ents...), tws...)
	before := tableFingerprint(t, pool)
	run := func(at time.Duration, want int, why string) {
		t.Helper()
		if n, err := rep.SweepOverdueReviews(context.Background(), base.Add(at), 5); err != nil || n != want {
			t.Fatalf("%s: sweep = %d, %v, want %d", why, n, err, want)
		}
	}
	run(time.Hour, len(all), "bucket 0")
	run(time.Hour+time.Minute, 0, "bucket 0 again")
	run(7*time.Hour, len(all), "bucket 1")
	run(7*time.Hour, 0, "bucket 1 again")
	run(13*time.Hour, len(all), "bucket 2")
	got, _ := eventKeys(t, pool, overdueTypes()...)
	if len(got) != 3*len(all) {
		t.Fatalf("%d distinct alerts, want %d", len(got), 3*len(all))
	}
	for _, k := range all {
		for _, dk := range []string{"review-overdue:" + k[1], "review-overdue:" + k[1] + ":1", "review-overdue:" + k[1] + ":2"} {
			if got[k[0]+"|"+k[1]+"|"+dk] != 1 {
				t.Fatalf("%s %s announced %d times", k[0], dk, got[k[0]+"|"+k[1]+"|"+dk])
			}
		}
	}
	if tableFingerprint(t, pool) != before {
		t.Fatal("a repeat changed a switch")
	}
}

func TestPaging_DueSoon_AllSwitchesAnnouncedOnce_AcrossPageSizes(t *testing.T) {
	for _, page := range []int{1, 5, 7, 23, 35, 100} {
		t.Run(fmt.Sprintf("page=%d", page), func(t *testing.T) {
			s, pool := containmentStore(t)
			_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events`)
			base := pagingBase(t, pool)
			ents := seedEngagedEntity(t, pool, base, 23, 7)
			tws := seedEngagedTenantWide(t, pool, base, 12, 5)
			seedNeverAnnounced(t, pool, base)
			// one switch beyond the window and one already past: never announced by due-soon
			if _, err := pool.Exec(context.Background(), `INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, purpose, requested_by, expires_at)
				VALUES ('far', 'pt-far', 'le-far', 'DISPUTE_FINALIZATION', 'seeded for paging tests', 'req', $1::timestamptz + interval '20 days')`, base); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(context.Background(), `UPDATE legal_containment_switches SET status='ENGAGED', approved_by='appr', approved_at=now() WHERE tenant_id='pt-far'`); err != nil {
				t.Fatal(err)
			}
			before := tableFingerprint(t, pool)
			// every seeded deadline is within [base, base+10min): the window [base-1h, base-1h+3h) covers them
			now := base.Add(-time.Hour)
			n, err := s.SweepDueSoonReviews(context.Background(), now, 3*time.Hour, page)
			if err != nil || n != len(ents)+len(tws) {
				t.Fatalf("sweep = %d, %v, want %d", n, err, len(ents)+len(tws))
			}
			got, corr := eventKeys(t, pool, dueSoonTypes()...)
			wantOneEach(t, got, append(append([][2]string{}, ents...), tws...), func(id string) string { return "review-due-soon:" + id }, "first run")
			if len(corr) != 1 {
				t.Fatalf("one run must carry ONE correlation id, got %d", len(corr))
			}
			if n, err := s.SweepDueSoonReviews(context.Background(), now, 3*time.Hour, page); err != nil || n != 0 {
				t.Fatalf("second run = %d, %v, want 0", n, err)
			}
			if tableFingerprint(t, pool) != before {
				t.Fatal("the sweep changed a switch")
			}
		})
	}
}

func TestPaging_DueSoon_RealPageSize_MoreThan500(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 1100 switches")
	}
	s, pool := containmentStore(t)
	_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events`)
	base := pagingBase(t, pool)
	ents := seedEngagedEntity(t, pool, base, 1100, 40)
	tws := seedEngagedTenantWide(t, pool, base, 600, 40)
	n, err := s.SweepDueSoonReviews(context.Background(), base.Add(-time.Hour), 72*time.Hour, 0)
	if err != nil || n != 1700 {
		t.Fatalf("sweep = %d, %v, want 1700", n, err)
	}
	got, corr := eventKeys(t, pool, dueSoonTypes()...)
	wantOneEach(t, got, append(append([][2]string{}, ents...), tws...), func(id string) string { return "review-due-soon:" + id }, "real page size")
	if len(corr) != 1 {
		t.Fatalf("correlation ids %d", len(corr))
	}
}
