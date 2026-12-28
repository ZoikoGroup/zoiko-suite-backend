package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	kafka "github.com/segmentio/kafka-go"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/outbox"
)

type a10Rec struct{ n []string }

func (r *a10Rec) WriteMessages(_ context.Context, m ...kafka.Message) error {
	for _, x := range m {
		r.n = append(r.n, string(x.Value))
	}
	return nil
}

// A10: a containment event carries the switch's row version and typed states; a tenant-wide event carries none of the A10
// attributes and no legal entity (none is invented); in enforce mode a malformed row (a sweep event used to be
// quarantined here; since the per-run system correlation id it is delivered).
func TestA10_ContainmentEventsCarryLegalContext_TenantWideUnchanged_EnforceQuarantinesMalformed(t *testing.T) {
	events.SetResidencyRegion("test-region")
	s, pool := containmentStore(t)
	bg := context.Background()
	_, _ = pool.Exec(bg, `DELETE FROM outbox_events`)
	sw := engage(t, s, tctx("tenant-a"), "le-1", containment.ClassShareFilingCertification)
	tengage(t, s, "tenant-a")

	payload := func(eventType string) map[string]any {
		var raw []byte
		if err := pool.QueryRow(bg, `SELECT payload::text::bytea FROM outbox_events WHERE event_type=$1`, eventType).Scan(&raw); err != nil {
			t.Fatalf("%s: %v", eventType, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	p := payload("containment.switch.engaged")
	if p["aggregaterowversion"] != float64(sw.RowVersion) || p["effectiveatstate"] != "UNKNOWN" || p["jurisdictionstate"] != "NOT_CONFIGURED" ||
		p["profilestate"] != "NOT_CONFIGURED" || p["evidencestate"] != "NOT_CHECKED" || p["causationid"] != "corr-appr-1" || p["legalentityid"] != "le-1" {
		t.Fatalf("legal context: %+v", p)
	}
	tw := payload("tenant_containment.engaged")
	for _, k := range []string{"aggregaterowversion", "effectiveatstate", "jurisdictionstate", "evidencestate", "legalentityid"} {
		if _, ok := tw[k]; ok {
			t.Errorf("tenant-wide event must not carry %s", k)
		}
	}

	// A review-overdue alert is system-run: it carries its run id as correlation, so strict mode delivers it.
	if n, err := s.SweepOverdueReviews(bg, time.Now().Add(48*time.Hour), 100); err != nil || n != 2 {
		t.Fatalf("sweep = %d %v", n, err)
	}
	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	w := &a10Rec{}
	relay := outbox.NewRelay(pool, events.NewKafkaPublisherWithWriter(w, "topic", nil), time.Second, 50, nil)
	for i := 0; i < 5; i++ {
		relay.RelayOnce(bg)
	}
	rows, err := pool.Query(bg, `SELECT event_type, quarantine_reason, published_at IS NOT NULL FROM outbox_events ORDER BY event_type`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var et string
		var reason *string
		var published bool
		if err := rows.Scan(&et, &reason, &published); err != nil {
			t.Fatal(err)
		}
		switch {
		case reason != nil:
			got[et] = *reason
		case published:
			got[et] = "published"
		default:
			got[et] = "pending"
		}
	}
	// per-entity requested/engaged (correlated) and tenant-wide (no A10 attributes) deliver; the per-entity overdue alert carries its sweep run id and is delivered too.
	want := map[string]string{
		"containment.switch.requested": "published", "containment.switch.engaged": "published",
		"containment.switch.review_overdue": "published",
		"tenant_containment.requested":      "published", "tenant_containment.engaged": "published", "tenant_containment.review_overdue": "published",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}
