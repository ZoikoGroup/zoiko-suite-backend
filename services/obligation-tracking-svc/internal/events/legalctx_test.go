package events_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	kafka "github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/obligation-tracking-svc/internal/events"
	"zoiko.io/obligation-tracking-svc/internal/outbox"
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
	if p.ObligationID == "" {
		p.ObligationID = "obl-1"
	}
	raw, err := events.BuildEnvelope(events.NewEvent("evt-1", p))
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

func i64(n int64) *int64 { return &n }

func TestA10_ObligationAndDisputeEventsStateTypedValuesExplicitly(t *testing.T) {
	for _, et := range []string{"obligation.created", "obligation.dispute_raised", "obligation.dispute_resolved"} {
		raw := a10Build(t, et, events.PublishParams{LegalEntityID: "le-1", ActorID: "u-1", CorrelationID: "corr-1", AggregateRowVersion: i64(3),
			Payload: map[string]any{"x": 1}})
		for k, want := range map[string]string{"aggregaterowversion": "3", "effectiveatstate": "UNKNOWN", "jurisdictionstate": "NOT_CONFIGURED",
			"profilestate": "NOT_CONFIGURED", "evidencestate": "NOT_CHECKED", "causationid": "corr-1", "causation_id": "corr-1", "legalentityid": "le-1"} {
			if got := a10Member(raw, k); got != want {
				t.Errorf("%s: %s = %q, want %q", et, k, got, want)
			}
		}
		for _, k := range []string{"effectiveat", "jurisdiction", "profileversion", "evidenceref", "aggregateid", "aggregateversion"} {
			if a10Member(raw, k) != "" {
				t.Errorf("%s: %s must not be invented", et, k)
			}
		}
		if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); !vr.OK() {
			t.Errorf("%s: complete event reported malformed: %+v", et, vr)
		}
	}
}

func TestA10_EvidenceRefIsReadOnlyWhereThePayloadCarriesOne(t *testing.T) {
	raw := a10Build(t, "obligation.dispute_remedy_fulfilment_recorded", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", AggregateRowVersion: i64(2),
		Payload: map[string]any{"remedy_fulfilment_record": map[string]any{"evidence_ref": "ev-9"}}})
	if a10Member(raw, "evidenceref") != "ev-9" || a10Member(raw, "evidencestate") != "REFERENCED" {
		t.Fatalf("%s", raw)
	}
	raw = a10Build(t, "obligation.evidence_recorded", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", AggregateRowVersion: i64(2),
		Payload: map[string]any{"reference": "doc-5"}})
	if a10Member(raw, "evidenceref") != "doc-5" {
		t.Fatalf("%s", raw)
	}
	// "reference" is only an evidence reference on the evidence event
	raw = a10Build(t, "obligation.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", AggregateRowVersion: i64(1),
		Payload: map[string]any{"reference": "not-evidence"}})
	if a10Member(raw, "evidenceref") != "" || a10Member(raw, "evidencestate") != "NOT_CHECKED" {
		t.Fatalf("%s", raw)
	}
}

func TestA10_TenantWideEventHasNoLegalEntityAndInventsNone(t *testing.T) {
	raw := a10Build(t, "tenant_containment.engaged", events.PublishParams{ActorID: "u-1", CorrelationID: "corr-1", AggregateRowVersion: i64(2),
		Payload: map[string]any{"tenant_switch_id": "tcsw-1"}})
	if a10Member(raw, "legalentityid") != "" || a10Member(raw, "legal_entity_id") != "" {
		t.Fatalf("a tenant-wide event must carry no legal entity: %s", raw)
	}
	if a10Member(raw, "aggregaterowversion") != "2" || a10Member(raw, "jurisdictionstate") != "NOT_CONFIGURED" {
		t.Fatalf("%s", raw)
	}
}

func TestA10_PublicationValidation_ReportOnlyByDefault_EnforcedByFlag(t *testing.T) {
	events.SetResidencyRegion("uk")
	bad := a10Build(t, "obligation.created", events.PublishParams{LegalEntityID: "le-1", Payload: map[string]any{"x": 1}}) // no correlation, no version
	good := a10Build(t, "obligation.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", AggregateRowVersion: i64(1), Payload: map[string]any{"x": 1}})
	tenantWide := a10Build(t, "tenant_containment.engaged", events.PublishParams{CorrelationID: "c", AggregateRowVersion: i64(1), Payload: map[string]any{"x": 1, "tenant_switch_id": "tcsw-1"}})
	tenantBad := a10Build(t, "tenant_containment.engaged", events.PublishParams{Payload: map[string]any{"x": 1, "tenant_switch_id": "tcsw-1"}})
	var old map[string]json.RawMessage
	_ = json.Unmarshal(bad, &old)
	for _, k := range []string{"effectiveatstate", "evidencestate", "jurisdictionstate", "profilestate", "aggregaterowversion"} {
		delete(old, k)
	}
	legacyRow, _ := json.Marshal(old)

	deliver := func(raw []byte) (*a10Writer, error) {
		w := &a10Writer{}
		return w, events.NewKafkaPublisherWithWriter(w, "topic", zap.NewNop()).PublishOutbox(context.Background(), "id-1", "obl-1", raw)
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
	for name, raw := range map[string][]byte{"well-formed": good, "pre-A10 row": legacyRow, "tenant-wide without a legal entity": tenantWide} {
		if w, err := deliver(raw); err != nil || len(w.msgs) != 1 {
			t.Fatalf("%s must be delivered: %v", name, err)
		}
	}
	// the legal-entity exemption is the only one: a tenant-wide event missing anything else is still refused
	if _, err := deliver(tenantBad); err == nil || strings.Contains(err.Error(), "legalentityid") {
		t.Fatalf("tenant-wide event missing correlation must be refused without blaming legalentityid: %v", err)
	}
}

func TestF6_ReviewDueSoonEventTypesAreMapped(t *testing.T) {
	for legacy, want := range map[string]string{
		"containment.switch.review_due_soon": "com.zoikosuite.legal.dispute-containment-switch.review-due-soon",
		"tenant_containment.review_due_soon": "com.zoikosuite.legal.obligation-tenant-containment.review-due-soon",
	} {
		if got, ok := events.CanonicalType(legacy); !ok || got != want {
			t.Errorf("%s = %q %v, want %q", legacy, got, ok, want)
		}
	}
}
