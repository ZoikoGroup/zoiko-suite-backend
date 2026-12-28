package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/outbox"
)

// A system-run sweep names itself: all events of one run share one fresh correlation id (also the causation id), two runs
// differ, the system actor stays, and strict mode no longer quarantines them. Human-triggered events keep their own ids.
func TestSweepRunID_SharedPerRun_DistinctAcrossRuns_StrictDelivers(t *testing.T) {
	events.SetResidencyRegion("test-region")
	s, pool := containmentStore(t)
	bg := context.Background()
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	engage(t, s, tctx("tenant-a"), "le-1", containment.ClassShareFilingCertification)
	engage(t, s, tctx("tenant-b"), "le-2", containment.ClassShareFilingCertification)
	tengage(t, s, "tenant-a")

	ids := func(eventType string) (corr, caus, actor []string) {
		rows, err := pool.Query(bg, `SELECT payload::text::bytea FROM outbox_events WHERE event_type=$1`, eventType)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			c, _ := m["correlation_id"].(string)
			k, _ := m["causation_id"].(string)
			a, _ := m["actor_id"].(string)
			corr, caus, actor = append(corr, c), append(caus, k), append(actor, a)
		}
		return
	}

	late := time.Now().Add(48 * time.Hour)
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 3 {
		t.Fatalf("run 1 = %d %v", n, err)
	}
	var run1 string
	for _, et := range []string{containment.EventReviewOverdue, containment.EventTenantReviewOverdue} {
		corr, caus, actor := ids(et)
		for i := range corr {
			if corr[i] == "" || actor[i] != containment.ReviewSweepActor {
				t.Fatalf("%s: correlation %q actor %q", et, corr[i], actor[i])
			}
			if !strings.HasPrefix(corr[i], events.SystemRunPrefix) || len(corr[i]) <= len(events.SystemRunPrefix) {
				t.Fatalf("run id %q must be %s<uuid>", corr[i], events.SystemRunPrefix)
			}
			if run1 == "" {
				run1 = corr[i]
			}
			if corr[i] != run1 {
				t.Fatalf("events of one run must share one id: %q vs %q", corr[i], run1)
			}
			if et == containment.EventReviewOverdue && caus[i] != corr[i] {
				t.Fatalf("causation %q must equal the run id %q", caus[i], corr[i])
			}
		}
	}

	// a second run (due-soon, a different sweep) gets its own id
	if n, err := s.SweepDueSoonReviews(bg, time.Now().Add(23*time.Hour+30*time.Minute), time.Hour, 100); err != nil || n != 3 {
		t.Fatalf("run 2 = %d %v", n, err)
	}
	var run2 string
	for _, et := range []string{containment.EventReviewDueSoon, containment.EventTenantReviewDueSoon} {
		corr, _, _ := ids(et)
		for _, c := range corr {
			if c == "" || c == run1 {
				t.Fatalf("a new run must have a new id: %q (run 1 %q)", c, run1)
			}
			if run2 == "" {
				run2 = c
			}
			if c != run2 {
				t.Fatalf("due-soon events of one run differ: %q vs %q", c, run2)
			}
		}
	}

	// human-triggered events are untouched: their correlation id is the caller's, not a run id
	corr, _, _ := ids("containment.switch.engaged")
	for _, c := range corr {
		if c == run1 || c == run2 {
			t.Fatalf("a human event carries a sweep run id: %q", c)
		}
	}

	// strict mode: none of the sweep events is quarantined
	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	relay := outbox.NewRelay(pool, events.NewKafkaPublisherWithWriter(&a10Rec{}, "topic", nil), time.Second, 50, nil)
	for i := 0; i < 8; i++ {
		relay.RelayOnce(bg)
	}
	var quarantined int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM outbox_events WHERE quarantine_reason IS NOT NULL`).Scan(&quarantined); err != nil || quarantined != 0 {
		t.Fatalf("quarantined = %d, %v", quarantined, err)
	}
}
