package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/events"
	"zoiko.io/obligations-svc/internal/store"
)

type a10Writer struct{ n []string }

func (w *a10Writer) WriteMessages(_ context.Context, m ...kafka.Message) error {
	for _, x := range m {
		w.n = append(w.n, string(x.Value))
	}
	return nil
}

func (e *clockEnv) outboxPayload(t *testing.T, eventType string) map[string]any {
	t.Helper()
	var raw []byte
	if err := e.admin.QueryRow(context.Background(),
		`SELECT event_payload FROM event_outbox WHERE event_type = $1 ORDER BY created_at DESC LIMIT 1`, eventType).Scan(&raw); err != nil {
		t.Fatalf("read %s: %v", eventType, err)
	}
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A10: a clock event carries the clock's row_version after the write, the command correlation as its cause, the
// jurisdiction and pack the event already names, and explicit typed gaps; an event about an aggregate with no row_version
// states none; and in enforce mode a malformed row is parked by the relay (kept, FAILED, MALFORMED_EVENT) for redrive.
func TestA10_ClockEventsCarryLegalContext_AndEnforceModeParksAMalformedRow(t *testing.T) {
	events.SetResidencyRegion("local")
	e := newClockEnv(t)
	c := e.start(t, "a10", time.Now().UTC().Add(48*time.Hour), domain.ClockClassRegulatory)
	done, err := e.s.ApplyClockCommand(e.ctx, domain.ClockCommandParams{ClockID: c.ClockID, Command: domain.ClockCommandSatisfy,
		ExpectedVersion: c.RowVersion, Actor: "maker-1", CorrelationID: "corr-sat", EvidenceRefs: []string{"SUPPORTING_DOCUMENT:doc-1"}, Now: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}

	p := e.outboxPayload(t, "obligation.clock.started")
	for k, want := range map[string]any{"aggregaterowversion": float64(c.RowVersion), "effectiveatstate": "UNKNOWN", "jurisdiction": "GB",
		"jurisdictionstate": "KNOWN", "profilestate": "KNOWN", "packversion": "pv-1", "evidencestate": "NOT_CHECKED", "causationid": "corr-a10"} {
		if p[k] != want {
			t.Errorf("started: %s = %v, want %v", k, p[k], want)
		}
	}
	f := e.outboxPayload(t, "obligation.clock.fulfilled")
	if f["aggregaterowversion"] != float64(done.RowVersion) || done.RowVersion <= c.RowVersion || f["causationid"] != "corr-sat" {
		t.Errorf("fulfilled: version %v (clock %d, started at %d), causation %v", f["aggregaterowversion"], done.RowVersion, c.RowVersion, f["causationid"])
	}
	for _, k := range []string{"aggregateid", "aggregateversion", "effectiveat"} {
		if _, ok := f[k]; ok {
			t.Errorf("%s must not be on the wire", k)
		}
	}
	// the obligation aggregate has no row_version: the event says nothing, never a guess
	var oblEvent string
	if err := e.admin.QueryRow(context.Background(), `SELECT event_type FROM event_outbox WHERE event_type LIKE 'obligation.created' LIMIT 1`).Scan(&oblEvent); err == nil {
		if _, ok := e.outboxPayload(t, "obligation.created")["aggregaterowversion"]; ok {
			t.Error("obligation.created must not state a row version: the obligation has none")
		}
	}

	// one event with no correlation id (so no cause): malformed under A10
	bad, err := events.BuildEnvelope(map[string]any{"event_id": "evt-bad", "event_type": "obligation.updated", "emitted_at": time.Now().UTC().Format(time.RFC3339),
		"tenant_id": testTenantID, "legal_entity_id": "le-1", "actor_id": "u-1", "payload": map[string]any{"obligation_id": "o-bad"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.Exec(context.Background(), `INSERT INTO event_outbox (tenant_id, event_type, event_payload, correlation_id) VALUES ($1, 'obligation.updated', $2, 'x')`, testTenantID, bad); err != nil {
		t.Fatal(err)
	}

	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	w := &a10Writer{}
	pub := events.NewPublisherWithWriter(zap.NewNop(), "topic", w, nil)
	published, failed, err := e.s.RelayOutbox(context.Background(), 100, func(ctx context.Context, ev store.OutboxEvent) error {
		return pub.PublishEnvelope(ctx, ev.OutboxID, ev.EventPayload)
	})
	if err != nil {
		t.Fatal(err)
	}
	var status, lastErr string
	if err := e.admin.QueryRow(context.Background(), `SELECT status, coalesce(last_error,'') FROM event_outbox WHERE event_payload->>'event_id' = 'evt-bad'`).Scan(&status, &lastErr); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" || !strings.HasPrefix(lastErr, events.QuarantineMalformedEvent) || !strings.Contains(lastErr, "correlationid") {
		t.Fatalf("malformed row: status=%s last_error=%q", status, lastErr)
	}
	statusOf := func(eventType string) (s string, attempts int) {
		_ = e.admin.QueryRow(context.Background(), `SELECT status, attempts FROM event_outbox WHERE event_type = $1 ORDER BY created_at DESC LIMIT 1`, eventType).Scan(&s, &attempts)
		return
	}
	if s, n := statusOf("obligation.clock.fulfilled"); s != "PUBLISHED" || n != 0 {
		t.Errorf("a well-formed clock event must be delivered: %s attempts=%d", s, n)
	}
	// the obligation events of this service carry no row version (the obligation has none): in enforce mode they are parked, at once
	if s, n := statusOf("obligation.created"); s != "FAILED" || n != 1 {
		t.Errorf("obligation.created: %s attempts=%d, want FAILED after one attempt", s, n)
	}
	var pending int
	_ = e.admin.QueryRow(context.Background(), `SELECT count(*) FROM event_outbox WHERE status = 'PENDING' AND destination = 'KAFKA'`).Scan(&pending)
	if pending != 0 || published < 3 || len(w.n) != published || failed < 2 {
		t.Fatalf("pending=%d published=%d delivered=%d failed=%d", pending, published, len(w.n), failed)
	}
}
