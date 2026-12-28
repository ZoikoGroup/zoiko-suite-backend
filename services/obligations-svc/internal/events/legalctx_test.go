package events_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/events"
)

type a10Writer struct{ msgs []kafka.Message }

func (f *a10Writer) WriteMessages(_ context.Context, m ...kafka.Message) error {
	f.msgs = append(f.msgs, m...)
	return nil
}

func a10Legacy(extra map[string]any) map[string]any {
	m := map[string]any{"event_id": "evt-1", "event_type": "obligation.clock.fulfilled", "emitted_at": "2026-12-01T10:00:00Z", "tenant_id": "t-1",
		"legal_entity_id": "le-1", "actor_id": "u-1", "correlation_id": "corr-1", "payload": map[string]any{"clock_id": "ck-1"}}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func a10Build(t *testing.T, legacy any) []byte {
	t.Helper()
	events.SetResidencyRegion("uk")
	raw, err := events.BuildEnvelope(legacy)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func a10Member(raw []byte, k string) string {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	return strings.Trim(string(m[k]), `"`)
}

func TestA10_StatesAreExplicitAndNothingIsInvented(t *testing.T) {
	v := int64(3)
	raw := a10Build(t, events.WithLegal(a10Legacy(map[string]any{"jurisdiction": "GB", "rule_refs": map[string]any{"pack_version_id": "pv-1"}}),
		events.LegalFacts{AggregateID: "ck-1", RowVersion: &v}))
	for k, want := range map[string]string{"aggregaterowversion": "3", "effectiveatstate": "UNKNOWN", "jurisdiction": "GB", "jurisdictionstate": "KNOWN",
		"packversion": "pv-1", "profilestate": "KNOWN", "evidencestate": "NOT_CHECKED", "causationid": "corr-1", "causation_id": "corr-1"} {
		if got := a10Member(raw, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"effectiveat", "evidenceref", "profileversion", "aggregateid", "aggregateversion"} {
		if a10Member(raw, k) != "" {
			t.Errorf("%s must not be invented", k)
		}
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); !vr.OK() {
		t.Errorf("complete event reported malformed: %+v", vr)
	}
	// no jurisdiction, no pack: explicit gaps, still well-formed
	raw = a10Build(t, events.WithLegal(a10Legacy(nil), events.LegalFacts{AggregateID: "ck-1", RowVersion: &v}))
	if a10Member(raw, "jurisdictionstate") != "NOT_CONFIGURED" || a10Member(raw, "profilestate") != "NOT_CONFIGURED" || a10Member(raw, "jurisdiction") != "" {
		t.Fatalf("%s", raw)
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); !vr.OK() {
		t.Errorf("explicit gaps are not malformed: %+v", vr)
	}
}

func TestA10_RowVersionOnlyForTheSubjectAggregate_AndNoneWithoutFacts(t *testing.T) {
	v := int64(4)
	raw := a10Build(t, events.WithLegal(a10Legacy(nil), events.LegalFacts{AggregateID: "another-id", RowVersion: &v}))
	if a10Member(raw, "aggregaterowversion") != "" {
		t.Fatalf("version of a different aggregate stated: %s", raw)
	}
	raw = a10Build(t, a10Legacy(nil)) // plain legacy envelope, as before
	if a10Member(raw, "aggregaterowversion") != "" {
		t.Fatalf("version stated without a source: %s", raw)
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); vr.OK() {
		t.Fatal("an event with no row version must be reported as missing it")
	}
}

func TestA10_CauseIsKeptWhenTheProducerNamesOne_AndCorrelationIsTheFallback(t *testing.T) {
	raw := a10Build(t, a10Legacy(map[string]any{"causation_id": "evt-cause"}))
	if a10Member(raw, "causationid") != "evt-cause" || a10Member(raw, "causation_id") != "evt-cause" {
		t.Fatalf("%s", raw)
	}
	legacy := a10Legacy(nil)
	delete(legacy, "correlation_id")
	raw = a10Build(t, legacy)
	if a10Member(raw, "causationid") != "" || a10Member(raw, "causation_id") != "" {
		t.Fatalf("no cause may be invented: %s", raw)
	}
}

func TestA10_LegacyMembersKept(t *testing.T) {
	raw := a10Build(t, events.WithLegal(a10Legacy(nil), events.LegalFacts{}))
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	for _, k := range []string{"event_id", "event_type", "tenant_id", "legal_entity_id", "actor_id", "correlation_id", "emitted_at", "payload", "specversion", "tenantid"} {
		if _, ok := m[k]; !ok {
			t.Errorf("member %s lost", k)
		}
	}
}

func TestA10_PublicationReportsByDefaultAndRefusesWhenStrict(t *testing.T) {
	legacy := a10Legacy(nil)
	delete(legacy, "correlation_id") // no cause: malformed
	bad := a10Build(t, legacy)
	w := &a10Writer{}
	pub := events.NewPublisherWithWriter(zap.NewNop(), "topic", w, nil)
	events.SetStrictPayload(false)
	if err := pub.PublishEnvelope(context.Background(), "k", bad); err != nil || len(w.msgs) != 1 {
		t.Fatalf("report mode must deliver: err=%v n=%d", err, len(w.msgs))
	}
	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	err := pub.PublishEnvelope(context.Background(), "k", bad)
	reason, permanent := domain.PermanentReason(err)
	if err == nil || !permanent || reason != events.QuarantineMalformedEvent || len(w.msgs) != 1 {
		t.Fatalf("strict mode must refuse with a permanent MALFORMED_EVENT: err=%v n=%d", err, len(w.msgs))
	}
	if !strings.Contains(err.Error(), "correlationid") {
		t.Errorf("reason must name the missing attributes: %v", err)
	}
	v := int64(1)
	good := a10Build(t, events.WithLegal(a10Legacy(nil), events.LegalFacts{AggregateID: "ck-1", RowVersion: &v}))
	if err := pub.PublishEnvelope(context.Background(), "k", good); err != nil {
		t.Fatalf("well-formed event refused: %v", err)
	}
	old := []byte(`{"specversion":"1.0","event_type":"obligation.created","tenantid":"t"}`)
	if err := pub.PublishEnvelope(context.Background(), "k", old); err != nil {
		t.Fatalf("pre-A10 row refused: %v", err)
	}
}
