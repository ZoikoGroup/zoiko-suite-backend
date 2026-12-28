package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/obligation-tracking-svc/internal/containment"
	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/events"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// A system sweep run has no human command, so it mints ONE correlation id for the run (fresh UUID, shared by every event
// the run emits, also the causation id). The actor stays the existing system marker. Dedupe keys never use it.

type sweepRow struct {
	typ, corr, causation, actor string
	payload                     []byte
}

func findKey(v any, names ...string) string {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			for _, n := range names {
				if strings.EqualFold(k, n) {
					if s, ok := val.(string); ok {
						return s
					}
				}
			}
		}
		for _, val := range x {
			if s := findKey(val, names...); s != "" {
				return s
			}
		}
	case []any:
		for _, val := range x {
			if s := findKey(val, names...); s != "" {
				return s
			}
		}
	}
	return ""
}

func sweepEvents(t *testing.T, pool *pgxpool.Pool, types ...string) []sweepRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT event_type, actor_id, correlation_id, payload::text FROM outbox_events WHERE event_type = ANY($1) ORDER BY created_at, outbox_event_id`, types)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []sweepRow
	for rows.Next() {
		var r sweepRow
		var p string
		if err := rows.Scan(&r.typ, &r.actor, &r.corr, &p); err != nil {
			t.Fatal(err)
		}
		r.payload = []byte(p)
		var m any
		if err := json.Unmarshal(r.payload, &m); err != nil {
			t.Fatal(err)
		}
		if got := findKey(m, "correlation_id", "correlationid"); got != r.corr {
			t.Fatalf("payload correlation %q != outbox column %q", got, r.corr)
		}
		r.causation = findKey(m, "causation_id", "causationid")
		out = append(out, r)
	}
	return out
}

type sweepWriter struct{ n int }

func (w *sweepWriter) WriteMessages(_ context.Context, m ...kafka.Message) error {
	w.n += len(m)
	return nil
}

func TestSweepCorrelation_ContainmentOneIDPerRun_DedupeUnchanged_StrictAccepts(t *testing.T) {
	s, pool := containmentStore(t)
	bg := context.Background()
	engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	engage(t, s, tctx("tenant-b"), "le-9", containment.ClassDisputeFinalization)
	tengage(t, s, "tenant-a")
	late := time.Now().Add(48 * time.Hour)

	// run 1: overdue (three switches)
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 3 {
		t.Fatalf("overdue run 1 = %d %v", n, err)
	}
	ov := sweepEvents(t, pool, containment.EventReviewOverdue, containment.EventTenantReviewOverdue)
	if len(ov) != 3 {
		t.Fatalf("overdue events = %d", len(ov))
	}
	run1 := ov[0].corr
	if !strings.HasPrefix(run1, events.SystemRunPrefix) || len(run1) <= len(events.SystemRunPrefix) {
		t.Fatal("sweep event has no correlation id")
	}
	for _, r := range ov {
		if r.corr != run1 || r.causation != run1 || r.actor != containment.ReviewSweepActor {
			t.Fatalf("one run must share one id (corr=causation) and keep the system actor: %+v", r)
		}
	}
	// strict mode: the sweep events are no longer parked for a missing correlation id
	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	w := &sweepWriter{}
	pub := events.NewKafkaPublisherWithWriter(w, "topic", zap.NewNop())
	for _, r := range ov {
		if err := pub.PublishOutbox(bg, "id", "agg", r.payload); err != nil && strings.Contains(err.Error(), "correlationid") {
			t.Fatalf("strict mode still parks a sweep event for correlation: %v", err)
		}
	}
	events.SetStrictPayload(false)

	// dedupe holds across runs: a second run announces nothing and the ids stay as they were
	if n, err := s.SweepOverdueReviews(bg, late, 100); err != nil || n != 0 {
		t.Fatalf("overdue run 2 = %d %v, want 0", n, err)
	}
	if got := sweepEvents(t, pool, containment.EventReviewOverdue, containment.EventTenantReviewOverdue); len(got) != 3 {
		t.Fatalf("a second run duplicated events: %d", len(got))
	}

	// a new switch overdue later: a second run announces it under a DIFFERENT id
	engage(t, s, tctx("tenant-c"), "le-5", containment.ClassDisputeFinalization)
	if n, err := s.SweepOverdueReviews(bg, late.Add(72*time.Hour), 100); err != nil || n != 1 {
		t.Fatalf("overdue run 3 = %d %v, want 1", n, err)
	}
	all := sweepEvents(t, pool, containment.EventReviewOverdue, containment.EventTenantReviewOverdue)
	if len(all) != 4 || all[3].corr == "" || all[3].corr == run1 {
		t.Fatalf("two runs must differ: %+v", all)
	}

	// due-soon: same rules
	swD := engage(t, s, tctx("tenant-d"), "le-7", containment.ClassDisputeFinalization)
	engage(t, s, tctx("tenant-e"), "le-7", containment.ClassDisputeFinalization)
	at := swD.ExpiresAt.Add(-time.Hour)
	n, err := s.SweepDueSoonReviews(bg, at, 2*time.Hour, 100)
	if err != nil || n < 2 {
		t.Fatalf("due-soon run 1 = %d %v", n, err)
	}
	ds := sweepEvents(t, pool, containment.EventReviewDueSoon, containment.EventTenantReviewDueSoon)
	if len(ds) != n {
		t.Fatalf("due-soon events %d != %d", len(ds), n)
	}
	for _, r := range ds {
		if r.corr == "" || r.corr != ds[0].corr || r.causation != r.corr || r.actor != containment.ReviewSweepActor {
			t.Fatalf("due-soon run must share one id: %+v", r)
		}
	}
	if ds[0].corr == run1 {
		t.Fatal("a due-soon run reused the overdue run's id")
	}
	if n2, err := s.SweepDueSoonReviews(bg, at, 2*time.Hour, 100); err != nil || n2 != 0 {
		t.Fatalf("due-soon run 2 = %d %v, want 0 (dedupe)", n2, err)
	}
}

func TestSweepCorrelation_DueSweepOneIDPerRun_HumanEventsKeepTheirCorrelation(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	activeObligation(t, s, tenantCtx("tenant-a"), "tenant-a", "le-us", "2026-12-17", "LOW", domain.ScheduleBasis{})
	activeObligation(t, s, tenantCtx("tenant-b"), "tenant-b", "le-us", "2026-12-10", "LOW", domain.ScheduleBasis{})
	if n, err := s.MarkDueSweep(context.Background(), now, 100); err != nil || n != 2 {
		t.Fatalf("run 1 = %d %v", n, err)
	}
	due := sweepEvents(t, pool, "obligation.due")
	if len(due) != 2 || !strings.HasPrefix(due[0].corr, events.SystemRunPrefix) || due[0].corr != due[1].corr || due[0].causation != due[0].corr || due[0].actor != store.DueSweepActor {
		t.Fatalf("one due-sweep run must share one id: %+v", due)
	}
	activeObligation(t, s, tenantCtx("tenant-a"), "tenant-a", "le-us", "2026-12-18", "LOW", domain.ScheduleBasis{})
	if n, err := s.MarkDueSweep(context.Background(), now.AddDate(0, 0, 2), 100); err != nil || n != 1 {
		t.Fatalf("run 2 = %d %v", n, err)
	}
	due = sweepEvents(t, pool, "obligation.due")
	if len(due) != 3 || due[2].corr == "" || due[2].corr == due[0].corr {
		t.Fatalf("two runs must differ: %+v", due)
	}
	// human-triggered events keep the caller's correlation id, untouched
	ctx := store.WithAudit(tenantCtx("tenant-h"), store.Audit{ActorID: "human-1", CorrelationID: "corr-human-1"})
	o := activeObligation(t, s, ctx, "tenant-h", "le-us", "2027-06-01", "LOW", domain.ScheduleBasis{})
	created := sweepEvents(t, pool, "obligation.created")
	found := false
	for _, r := range created {
		if strings.Contains(string(r.payload), o.ObligationID) {
			found = r.corr == "corr-human-1" && r.actor == "human-1"
		}
	}
	if !found {
		t.Fatalf("human event lost its correlation/actor: %+v", created)
	}
}
