package store_test

import (
	"context"
	"encoding/json"
	"testing"

	kafka "github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/events"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/outbox"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// A10: filing events carry the row version the write produced and the command's correlation as cause; a tenant-wide
// containment event carries no A10 member; in enforce mode a malformed row is quarantined (kept, reason set), and a
// pre-A10-shaped or well-formed one is delivered.
func TestA10_FilingEventContext_And_EnforceQuarantine(t *testing.T) {
	events.SetResidencyRegion("test-region")
	admin := freshTestDB(t)
	pool := storePool(t, admin)
	s := store.NewPgStore(pool)
	bg := context.Background()
	ctx := middleware.WithTenant(bg, "tenant-ft")

	f := newReq("2026Q4", "2026-01-31")
	if err := s.Create(ctx, f, meta); err != nil {
		t.Fatal(err)
	}
	f2 := newReq("2026Q3", "2026-01-31")
	if err := s.Create(ctx, f2, store.EventMeta{ActorID: "p1"}); err != nil { // no correlation: malformed under A10
		t.Fatal(err)
	}
	read := func(id string) map[string]any {
		var b []byte
		if err := admin.QueryRow(bg, `SELECT payload FROM outbox_events WHERE aggregate_id=$1`, id).Scan(&b); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := read(f.FilingID)
	if m["aggregaterowversion"] != float64(1) || m["causationid"] != "corr-1" || m["effectiveatstate"] != "UNKNOWN" || m["profilestate"] != "NOT_CONFIGURED" || m["evidencestate"] != "NOT_CHECKED" {
		t.Fatalf("legal context: %v", m)
	}
	if _, ok := m["aggregateid"]; ok {
		t.Error("aggregateid must stay off the wire")
	}

	// tenant-wide event: untouched, no A10 member, no entity
	cs := containment.NewStore(admin)
	tw := tengage(t, cs, "tenant-ft")
	var tb []byte
	if err := admin.QueryRow(bg, `SELECT payload FROM outbox_events WHERE aggregate_id=$1 AND event_type='tenant_containment.engaged'`, tw.TenantSwitchID).Scan(&tb); err != nil {
		t.Fatal(err)
	}
	var tm map[string]any
	_ = json.Unmarshal(tb, &tm)
	for _, k := range []string{"aggregaterowversion", "effectiveatstate", "jurisdictionstate", "evidencestate", "causationid", "legalentityid"} {
		if _, ok := tm[k]; ok {
			t.Errorf("tenant-wide event carries %s", k)
		}
	}

	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	w := &captureWriter{}
	pub := events.NewKafkaPublisherWithWriter(w, zap.NewNop())
	n := outbox.NewRelay(pool, pub, 0, 0, zap.NewNop()).RelayOnce(bg)
	if n != 2 { // the well-formed filing event and the tenant-wide one
		t.Fatalf("delivered %d, want 2", n)
	}
	var quarantined, published bool
	var reason string
	if err := admin.QueryRow(bg, `SELECT quarantined_at IS NOT NULL, coalesce(quarantine_reason,''), published_at IS NOT NULL FROM outbox_events WHERE aggregate_id=$1`, f2.FilingID).
		Scan(&quarantined, &reason, &published); err != nil {
		t.Fatal(err)
	}
	if !quarantined || published || reason != events.QuarantineMalformedEvent {
		t.Fatalf("malformed row: quarantined=%v published=%v reason=%q", quarantined, published, reason)
	}
}

type captureWriter struct{ n [][]byte }

func (c *captureWriter) WriteMessages(_ context.Context, m ...kafka.Message) error {
	for _, x := range m {
		c.n = append(c.n, x.Value)
	}
	return nil
}
