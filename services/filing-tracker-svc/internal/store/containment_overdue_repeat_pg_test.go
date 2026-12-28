package store_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"zoiko.io/filing-tracker-svc/internal/containment"
)

// Q7: with CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL set, a switch that stays overdue is announced again once per elapsed
// bucket, bucket = floor((now - expires_at) / interval). It never writes to a switch. The sweep is given the clock.

func TestQ7_OverdueRepeat_DefaultAnnouncesOnce(t *testing.T) {
	s, pool := containmentStore(t) // no interval: legacy behaviour
	bg := context.Background()
	sw := ctEngage(t, s, ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification)
	tw := tengage(t, s, "tenant-a")
	if n, err := s.SweepOverdueReviews(bg, sw.ExpiresAt.Add(time.Hour), 100); err != nil || n != 2 {
		t.Fatalf("first overdue sweep = %d %v, want 2", n, err)
	}
	for _, d := range []time.Duration{2 * time.Hour, 26 * time.Hour, 30 * 24 * time.Hour} {
		if n, err := s.SweepOverdueReviews(bg, sw.ExpiresAt.Add(d), 100); err != nil || n != 0 {
			t.Fatalf("sweep at +%s = %d %v, want 0 (announce once)", d, n, err)
		}
	}
	_ = tw
	var events, withRepeat int
	if err := pool.QueryRow(bg, `SELECT count(*), count(*) FILTER (WHERE payload::text LIKE '%overdue_repeat%') FROM outbox_events WHERE event_type IN ($1,$2)`,
		containment.EventReviewOverdue, containment.EventTenantReviewOverdue).Scan(&events, &withRepeat); err != nil {
		t.Fatal(err)
	}
	if events != 2 || withRepeat != 0 {
		t.Fatalf("default: %d events, %d carry overdue_repeat (the default payload must be unchanged)", events, withRepeat)
	}
}

func TestQ7_OverdueRepeat_OncePerBucket_NeverChangesASwitch(t *testing.T) {
	s, pool := containmentStore(t)
	s.WithOverdueRepeatInterval(2 * time.Hour)
	bg := context.Background()
	cls := containment.ClassPermitEvidenceVerification
	sw := ctEngage(t, s, ctxTenant("tenant-a"), "le-1", cls)
	tw := tengage(t, s, "tenant-a")
	snapshot := func(table string) string {
		var out string
		if err := pool.QueryRow(bg, `SELECT COALESCE(string_agg(x::text, '|' ORDER BY x::text), '') FROM `+table+` x`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	beforeSw, beforeTw := snapshot("legal_containment_switches"), snapshot("legal_tenant_containment")
	E, TE := sw.ExpiresAt, tw.ExpiresAt

	step := func(label string, d time.Duration, want int) {
		t.Helper()
		// the entity and tenant-wide switches have their own deadlines; advance both by the same offset past each
		got1, err := s.SweepOverdueReviews(bg, E.Add(d), 100)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		_ = TE
		if got1 != want {
			t.Fatalf("%s (+%s): announced %d, want %d", label, d, got1, want)
		}
	}
	// Both deadlines are within milliseconds of each other, so both switches sit in the same bucket at these offsets.
	step("bucket 0, first sight", time.Hour, 2)
	step("bucket 0, same bucket again", 90*time.Minute, 0)
	step("bucket 1", 2*time.Hour+5*time.Minute, 2)
	step("bucket 1 again", 2*time.Hour+10*time.Minute, 0)
	step("still bucket 1", 3*time.Hour+55*time.Minute, 0)
	step("bucket 2", 4*time.Hour+time.Minute, 2)
	step("skipped to bucket 7: one alert, no catch-up burst", 14*time.Hour+time.Minute, 2)
	step("bucket 7 again", 14*time.Hour+30*time.Minute, 0)

	// one audit row per (switch, bucket); the detail carries the bucket from 1 up and bucket 0 is the legacy shape
	rows, err := pool.Query(bg, `SELECT COALESCE((detail->>'bucket')::int, 0), (detail ? 'bucket') FROM legal_containment_audit
		WHERE switch_id = $1 AND action = 'REVIEW_OVERDUE' ORDER BY audit_id`, sw.SwitchID)
	if err != nil {
		t.Fatal(err)
	}
	var buckets []int
	for rows.Next() {
		var b int
		var has bool
		if err := rows.Scan(&b, &has); err != nil {
			t.Fatal(err)
		}
		if has != (b >= 1) {
			t.Fatalf("bucket %d: detail has bucket key = %v", b, has)
		}
		buckets = append(buckets, b)
	}
	rows.Close()
	if len(buckets) != 4 || buckets[0] != 0 || buckets[1] != 1 || buckets[2] != 2 || buckets[3] != 7 {
		t.Fatalf("audit buckets: %v, want [0 1 2 7]", buckets)
	}
	var twRows int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM legal_tenant_containment_audit WHERE tenant_switch_id = $1 AND action = 'REVIEW_OVERDUE'`, tw.TenantSwitchID).Scan(&twRows); err != nil || twRows != 4 {
		t.Fatalf("tenant-wide audit rows: %d %v", twRows, err)
	}

	// the event payload carries the bucket (repeat count) and still says the switch is engaged and blocking
	var payload string
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2 ORDER BY created_at DESC LIMIT 1`,
		containment.EventReviewOverdue, sw.SwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"overdue_repeat": 7`, `"status": "ENGAGED"`, `"overdue_review": true`, sw.SwitchID} {
		if !strings.Contains(payload, want) {
			t.Fatalf("entity repeat event lacks %q: %s", want, payload)
		}
	}
	if err := pool.QueryRow(bg, `SELECT payload::text FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2 ORDER BY created_at ASC LIMIT 1`,
		containment.EventTenantReviewOverdue, tw.TenantSwitchID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, `"overdue_repeat": 0`) || !strings.Contains(payload, `"overdue_review": true`) {
		t.Fatalf("tenant-wide event: %s", payload)
	}
	var corrIDs int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM outbox_events WHERE event_type IN ($1,$2) AND correlation_id NOT LIKE 'system:run:%'`,
		containment.EventReviewOverdue, containment.EventTenantReviewOverdue).Scan(&corrIDs); err != nil || corrIDs != 0 {
		t.Fatalf("events without a system:run correlation id: %d %v", corrIDs, err)
	}

	// never changes a switch, and the switch keeps blocking
	if snapshot("legal_containment_switches") != beforeSw || snapshot("legal_tenant_containment") != beforeTw {
		t.Fatal("a repeat changed a switch row (status, row_version, expires_at or anything else)")
	}
	if err := s.Check(ctxTenant("tenant-a"), "le-1", cls); !ctIsContained(err) {
		t.Fatalf("a repeat released a switch: %v", err)
	}
}

func TestQ7_OverdueRepeat_RestoredAndCancelledSwitchesStop(t *testing.T) {
	s, _ := containmentStore(t)
	s.WithOverdueRepeatInterval(time.Hour)
	bg := context.Background()
	cls := containment.ClassPermitEvidenceVerification
	sw := ctEngage(t, s, ctxTenant("tenant-b"), "le-9", cls)
	prop := ctPropose(t, s, ctxTenant("tenant-c"), "le-1", cls)
	if _, err := s.Cancel(ctxTenant("tenant-c"), prop.SwitchID, prop.RowVersion, ctActor("req-1")); err != nil {
		t.Fatal(err)
	}
	E := sw.ExpiresAt
	if n, err := s.SweepOverdueReviews(bg, E.Add(30*time.Minute), 100); err != nil || n != 1 {
		t.Fatalf("bucket 0 = %d %v, want 1 (the cancelled switch is never announced)", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, E.Add(time.Hour+time.Minute), 100); err != nil || n != 1 {
		t.Fatalf("bucket 1 = %d %v, want 1", n, err)
	}
	rv, err := s.Review(ctxTenant("tenant-b"), sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(ctxTenant("tenant-b"), sw.SwitchID, rv.RowVersion, "recon-1", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Duration{2*time.Hour + time.Minute, 5 * time.Hour, 48 * time.Hour} {
		if n, err := s.SweepOverdueReviews(bg, E.Add(d), 100); err != nil || n != 0 {
			t.Fatalf("a restored/cancelled switch was announced at +%s: %d %v", d, n, err)
		}
	}
}

// A switch announced before the upgrade (a legacy row, no bucket) is not announced again while it is still in bucket 0, and
// repeats from bucket 1.
func TestQ7_OverdueRepeat_UpgradeDoesNotReannounceBucketZero(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	sw := ctEngage(t, s, ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification)
	tw := tengage(t, s, "tenant-a")
	E := sw.ExpiresAt
	if n, err := s.SweepOverdueReviews(bg, E.Add(10*time.Minute), 100); err != nil || n != 2 { // legacy: no interval
		t.Fatalf("legacy announcement = %d %v", n, err)
	}
	_ = tw
	s.WithOverdueRepeatInterval(6 * time.Hour) // upgrade: the interval is now configured
	if n, err := s.SweepOverdueReviews(bg, E.Add(time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("an already-announced switch was announced again in bucket 0: %d %v", n, err)
	}
	if n, err := s.SweepOverdueReviews(bg, E.Add(6*time.Hour+time.Minute), 100); err != nil || n != 2 {
		t.Fatalf("bucket 1 after the upgrade = %d %v, want 2", n, err)
	}
	var rows int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM legal_containment_audit WHERE switch_id=$1 AND action='REVIEW_OVERDUE'`, sw.SwitchID).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("audit rows %d %v, want 2 (legacy + bucket 1)", rows, err)
	}
}

// The review-due-soon sweep (000022) is unaffected by the repeat.
func TestQ7_OverdueRepeat_DueSoonSweepUnaffected(t *testing.T) {
	s, pool := containmentStore(t)
	s.WithOverdueRepeatInterval(time.Hour)
	bg := context.Background()
	sw := ctEngage(t, s, ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification)
	E := sw.ExpiresAt
	for i := 0; i < 2; i++ {
		n, err := s.SweepDueSoonReviews(bg, E.Add(-30*time.Minute), time.Hour, 100)
		want := 1 - i
		if err != nil || n != want {
			t.Fatalf("due-soon pass %d = %d %v, want %d", i+1, n, err, want)
		}
	}
	for _, d := range []time.Duration{10 * time.Minute, 70 * time.Minute, 80 * time.Minute} {
		if _, err := s.SweepOverdueReviews(bg, E.Add(d), 100); err != nil {
			t.Fatal(err)
		}
		if n, err := s.SweepDueSoonReviews(bg, E.Add(d), time.Hour, 100); err != nil || n != 0 {
			t.Fatalf("due-soon announced an overdue switch: %d %v", n, err)
		}
	}
	var soon, overdue int
	if err := pool.QueryRow(bg, `SELECT count(*) FILTER (WHERE action='REVIEW_DUE_SOON'), count(*) FILTER (WHERE action='REVIEW_OVERDUE') FROM legal_containment_audit WHERE switch_id=$1`, sw.SwitchID).Scan(&soon, &overdue); err != nil {
		t.Fatal(err)
	}
	if soon != 1 || overdue != 2 {
		t.Fatalf("due-soon rows %d (want 1), overdue rows %d (want 2: bucket 0 and 1)", soon, overdue)
	}
}

// 000023 up / down / up. The down is safe: it restores the one-per-switch indexes, and REFUSES (changing nothing) if a repeat
// row exists.
func TestQ7_Migration000023_UpDownUp(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up, down := read("000023_containment_review_overdue_repeat.up.sql"), read("000023_containment_review_overdue_repeat.down.sql")
	bucketed := func() (n int) {
		if err := pool.QueryRow(bg, `SELECT count(*) FROM pg_indexes WHERE indexname IN ('uq_containment_audit_review_overdue','uq_tenant_containment_audit_review_overdue') AND indexdef LIKE '%bucket%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	total := func() (n int) {
		if err := pool.QueryRow(bg, `SELECT count(*) FROM pg_indexes WHERE indexname IN ('uq_containment_audit_review_overdue','uq_tenant_containment_audit_review_overdue')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	if bucketed() != 2 || total() != 2 {
		t.Fatalf("after up: %d bucketed of %d", bucketed(), total())
	}
	s.WithOverdueRepeatInterval(time.Hour)
	sw := ctEngage(t, s, ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification)
	E := sw.ExpiresAt
	if _, err := s.SweepOverdueReviews(bg, E.Add(time.Minute), 100); err != nil { // bucket 0 only
		t.Fatal(err)
	}
	if _, err := pool.Exec(bg, down); err != nil {
		t.Fatalf("down with only bucket-0 rows: %v", err)
	}
	if bucketed() != 0 || total() != 2 {
		t.Fatalf("after down: %d bucketed of %d", bucketed(), total())
	}
	if err := s.Check(ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification); !ctIsContained(err) {
		t.Fatalf("down released a containment: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(bg, up); err != nil {
			t.Fatalf("up #%d: %v", i+1, err)
		}
	}
	if bucketed() != 2 || total() != 2 {
		t.Fatalf("after up again: %d bucketed of %d", bucketed(), total())
	}
	// a repeat row exists: the down refuses and changes nothing
	if n, err := s.SweepOverdueReviews(bg, E.Add(time.Hour+time.Minute), 100); err != nil || n != 1 {
		t.Fatalf("bucket 1 = %d %v", n, err)
	}
	if _, err := pool.Exec(bg, down); err == nil || !strings.Contains(err.Error(), "000023 down refused") {
		t.Fatalf("down with a repeat row must refuse, got %v", err)
	}
	if bucketed() != 2 {
		t.Fatalf("a refused down changed the indexes: %d bucketed", bucketed())
	}
	var rows int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM legal_containment_audit WHERE switch_id=$1 AND action='REVIEW_OVERDUE'`, sw.SwitchID).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("a refused down changed the audit rows: %d %v", rows, err)
	}
}
