package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	kafka "github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/board-resolutions-svc/internal/events"
	"zoiko.io/board-resolutions-svc/internal/outbox"
)

type a10Writer struct{ msgs []kafka.Message }

func (f *a10Writer) WriteMessages(_ context.Context, m ...kafka.Message) error {
	f.msgs = append(f.msgs, m...)
	return nil
}

func build(t *testing.T, eventType string, p events.PublishParams) []byte {
	t.Helper()
	events.SetResidencyRegion("uk")
	p.EventType = eventType
	if p.TenantID == "" {
		p.TenantID = "t-1"
	}
	if p.EntityID == "" {
		p.EntityID = "res-1"
	}
	raw, err := events.BuildEnvelope(events.NewEvent("evt-1", p))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func member(t *testing.T, raw []byte, k string) string {
	t.Helper()
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	return strings.Trim(string(m[k]), `"`)
}

func TestA10_NonCertifyingEventStatesUnknownAndNotConfiguredExplicitly(t *testing.T) {
	v := int64(3)
	raw := build(t, "resolution.created", events.PublishParams{LegalEntityID: "le-1", ActorID: "u-1", CorrelationID: "corr-1", AggregateRowVersion: &v,
		Payload: map[string]any{"x": 1}})
	for k, want := range map[string]string{"aggregaterowversion": "3", "effectiveatstate": "UNKNOWN", "jurisdictionstate": "NOT_CONFIGURED",
		"profilestate": "NOT_CONFIGURED", "evidencestate": "NOT_CHECKED", "causationid": "corr-1", "causation_id": "corr-1"} {
		if got := member(t, raw, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"effectiveat", "jurisdiction", "profileversion", "evidenceref", "aggregateid", "aggregateversion"} {
		if member(t, raw, k) != "" {
			t.Errorf("%s must not be invented", k)
		}
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); !vr.OK() {
		t.Errorf("complete non-certifying event reported malformed: %+v", vr)
	}
}

func TestA10_CertifyingEventNeedsARealEffectiveTime(t *testing.T) {
	v := int64(5)
	eff := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	p := events.PublishParams{LegalEntityID: "le-1", ActorID: "u-1", CorrelationID: "corr-1", AggregateRowVersion: &v,
		Payload: map[string]any{"evidence_ref": "ev-9"}}
	p.EffectiveAt = &eff
	raw := build(t, "resolution.passed", p)
	if member(t, raw, "effectiveat") != "2026-06-01T00:00:00Z" || member(t, raw, "effectiveatstate") != "KNOWN" || member(t, raw, "evidenceref") != "ev-9" ||
		member(t, raw, "evidencestate") != "REFERENCED" {
		t.Fatalf("%s", raw)
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{Certifying: true}); !vr.OK() {
		t.Errorf("%+v", vr)
	}

	// No source for the effective time: nothing is stated, and the event is reported malformed.
	p.EffectiveAt = nil
	raw = build(t, "resolution.passed", p)
	if member(t, raw, "effectiveatstate") != "" || member(t, raw, "effectiveat") != "" {
		t.Fatalf("a certifying event must not state UNKNOWN or invent a time: %s", raw)
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{Certifying: true}); vr.OK() {
		t.Error("certifying event without an effective time passed")
	}
}

func TestA10_PublicationValidation_ReportOnlyByDefault_EnforcedByFlag(t *testing.T) {
	events.SetResidencyRegion("uk")
	// No correlation, no row version: malformed.
	bad := build(t, "resolution.created", events.PublishParams{LegalEntityID: "le-1", Payload: map[string]any{"x": 1}})
	good := build(t, "resolution.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", AggregateRowVersion: ptr(1), Payload: map[string]any{"x": 1}})
	// A row written before A10 carries none of the attributes and is never refused.
	var old map[string]json.RawMessage
	_ = json.Unmarshal(bad, &old)
	for _, k := range []string{"effectiveatstate", "evidencestate", "jurisdictionstate", "profilestate", "aggregaterowversion"} {
		delete(old, k)
	}
	legacyRow, _ := json.Marshal(old)

	deliver := func(raw []byte) (*a10Writer, error) {
		w := &a10Writer{}
		return w, events.NewKafkaPublisherWithWriter(w, "topic", zap.NewNop()).PublishOutbox(context.Background(), "id-1", "res-1", raw)
	}

	events.SetStrictPayload(false)
	if w, err := deliver(bad); err != nil || len(w.msgs) != 1 {
		t.Fatalf("report-only mode must deliver a malformed event: %v %d", err, len(w.msgs))
	}

	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	w, err := deliver(bad)
	if err == nil || len(w.msgs) != 0 {
		t.Fatalf("enforce mode must refuse a malformed event: %v %d", err, len(w.msgs))
	}
	if !outbox.IsPermanent(err) || !strings.Contains(err.Error(), "correlationid") {
		t.Errorf("must be a permanent error naming what is missing: %v", err)
	}
	if w, err := deliver(good); err != nil || len(w.msgs) != 1 {
		t.Fatalf("a well-formed event must be delivered: %v", err)
	}
	if w, err := deliver(legacyRow); err != nil || len(w.msgs) != 1 {
		t.Fatalf("a pre-A10 row must still be delivered: %v", err)
	}
	var perm error = err
	if errors.Unwrap(perm) == nil {
		t.Error("the permanent error must wrap its cause")
	}
}

func ptr(n int64) *int64 { return &n }
