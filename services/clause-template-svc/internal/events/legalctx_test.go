package events_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	kafka "github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/clause-template-svc/internal/events"
	"zoiko.io/clause-template-svc/internal/outbox"
)

type a10Writer struct{ msgs []kafka.Message }

func (f *a10Writer) WriteMessages(_ context.Context, m ...kafka.Message) error {
	f.msgs = append(f.msgs, m...)
	return nil
}

func a10Build(t *testing.T, eventType string, p events.PublishParams) []byte {
	t.Helper()
	events.SetResidencyRegion("uk")
	p.EventType = eventType
	if p.TenantID == "" {
		p.TenantID = "t-1"
	}
	if p.EntityID == "" {
		p.EntityID = "cl-1"
	}
	raw, err := events.BuildEnvelope(events.NewEvent("evt-1", p))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func a10Member(t *testing.T, raw []byte, k string) string {
	t.Helper()
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	return strings.Trim(string(m[k]), `"`)
}

func TestA10_EventStatesUnknownAndNotConfiguredExplicitly(t *testing.T) {
	v := int64(3)
	raw := a10Build(t, "clause.activated", events.PublishParams{LegalEntityID: "le-1", ActorID: "u-1", CorrelationID: "corr-1",
		AggregateRowVersion: &v, Payload: map[string]any{"x": 1}})
	for k, want := range map[string]string{"aggregaterowversion": "3", "effectiveatstate": "UNKNOWN", "jurisdictionstate": "NOT_CONFIGURED",
		"profilestate": "NOT_CONFIGURED", "evidencestate": "NOT_CHECKED", "causationid": "corr-1", "causation_id": "corr-1"} {
		if got := a10Member(t, raw, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"effectiveat", "jurisdiction", "profileversion", "evidenceref", "aggregateid", "aggregateversion"} {
		if a10Member(t, raw, k) != "" {
			t.Errorf("%s must not be invented", k)
		}
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); !vr.OK() {
		t.Errorf("complete event reported malformed: %+v", vr)
	}
}

// A row version is stated only for the aggregate the subject names.
func TestA10_RowVersionOnlyForTheSubjectAggregate(t *testing.T) {
	v := int64(4)
	p := events.PublishParams{LegalEntityID: "le-1", CorrelationID: "corr-1", AggregateRowVersion: &v, EntityID: "cl-1", Payload: map[string]any{}}
	p.EntityID = "cl-1"
	raw := a10Build(t, "clause.updated", p)
	if a10Member(t, raw, "aggregaterowversion") != "4" {
		t.Fatalf("version missing: %s", raw)
	}
}

func TestA10_JurisdictionKnownWhereTheEntityHasOneElseExplicitGap(t *testing.T) {
	v := int64(1)
	raw := a10Build(t, "clause.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", Jurisdiction: "us-delaware", AggregateRowVersion: &v})
	if a10Member(t, raw, "jurisdiction") != "us-delaware" || a10Member(t, raw, "jurisdictionstate") != "KNOWN" {
		t.Fatalf("%s", raw)
	}
	raw = a10Build(t, "clause.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", AggregateRowVersion: &v})
	if a10Member(t, raw, "jurisdiction") != "" || a10Member(t, raw, "jurisdictionstate") != "NOT_CONFIGURED" {
		t.Fatalf("%s", raw)
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); !vr.OK() {
		t.Fatalf("an explicit jurisdiction gap is not malformed: %+v", vr)
	}
}

func TestA10_EvidenceReferenceReadFromPayload(t *testing.T) {
	raw := a10Build(t, "template.approved", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c",
		Payload: map[string]any{"evidence_ref": "ev-9"}})
	if a10Member(t, raw, "evidenceref") != "ev-9" || a10Member(t, raw, "evidencestate") != "REFERENCED" {
		t.Fatalf("%s", raw)
	}
}

func TestA10_NoEffectiveTimeIsEverInvented(t *testing.T) {
	if events.IsCertifying("clause.activated") {
		t.Fatal("no clause-library event may be certifying while the service has no source for an effective time")
	}
}

func TestA10_PublicationReportsByDefaultAndRefusesWhenStrict(t *testing.T) {
	// no correlation, so no causation id: malformed under A10
	bad := a10Build(t, "clause.created", events.PublishParams{LegalEntityID: "le-1", ActorID: "u"})
	w := &a10Writer{}
	pub := events.NewKafkaPublisherWithWriter(w, "topic", zap.NewNop())
	events.SetStrictPayload(false)
	if err := pub.PublishOutbox(context.Background(), "o-1", "cl-1", bad); err != nil || len(w.msgs) != 1 {
		t.Fatalf("report mode must deliver: err=%v n=%d", err, len(w.msgs))
	}
	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	err := pub.PublishOutbox(context.Background(), "o-1", "cl-1", bad)
	if err == nil || !outbox.IsPermanent(err) || len(w.msgs) != 1 {
		t.Fatalf("strict mode must refuse with a permanent error: err=%v n=%d", err, len(w.msgs))
	}
	if !strings.Contains(err.Error(), "causationid") {
		t.Errorf("reason must name the missing attribute: %v", err)
	}
	// a well-formed event still goes through, and so does a pre-A10 row
	v := int64(1)
	good := a10Build(t, "clause.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", AggregateRowVersion: &v})
	if err := pub.PublishOutbox(context.Background(), "o-2", "cl-1", good); err != nil {
		t.Fatalf("well-formed event refused: %v", err)
	}
	old := []byte(`{"specversion":"1.0","event_type":"clause.created","tenantid":"t"}`)
	if err := pub.PublishOutbox(context.Background(), "o-3", "cl-1", old); err != nil {
		t.Fatalf("pre-A10 row refused: %v", err)
	}
}

// Wire format is unchanged by the A10 context for what it adds beside: the legacy members stay.
func TestA10_LegacyMembersKept(t *testing.T) {
	raw := a10Build(t, "clause.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", ActorID: "u"})
	for _, k := range []string{"event_id", "event_type", "tenant_id", "legal_entity_id", "actor_id", "correlation_id", "occurred_at", "payload", "specversion", "tenantid", "entity_id"} {
		if _, ok := map[string]json.RawMessage(mustMap(raw))[k]; !ok {
			t.Errorf("member %s lost", k)
		}
	}
}

func mustMap(raw []byte) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	return m
}
