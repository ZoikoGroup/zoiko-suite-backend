package events_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	kafka "github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/outbox"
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
	if p.ActionID == "" {
		p.ActionID = "act-1"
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

// An event that does not opt in renders exactly the members it rendered before: none of the A10 attributes.
func TestA10_UnsetLegalContextLeavesTheWireUnchanged(t *testing.T) {
	raw := a10Build(t, "corporate_action.created", events.PublishParams{LegalEntityID: "le-1", ActorID: "u", CorrelationID: "c1", Payload: map[string]any{"x": 1}})
	for _, k := range []string{"aggregaterowversion", "effectiveatstate", "jurisdictionstate", "profilestate", "evidencestate", "causationid", "causation_id"} {
		if _, present := mustMembers(raw)[k]; present {
			t.Errorf("%s must not appear when the legal context is unset", k)
		}
	}
	// Even with a row version supplied, no opt-in means no attributes.
	raw = a10Build(t, "corporate_action.created", events.PublishParams{LegalEntityID: "le-1", AggregateRowVersion: i64(4), Payload: map[string]any{"x": 1}})
	if _, present := mustMembers(raw)["aggregaterowversion"]; present {
		t.Error("row version leaked without opt-in")
	}
}

func mustMembers(raw []byte) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	return m
}

func TestA10_OptedInEventStatesTypedValuesAndInventsNothing(t *testing.T) {
	raw := a10Build(t, "corporate_action.created", events.PublishParams{LegalEntityID: "le-1", ActorID: "u", CorrelationID: "corr-1", LegalContext: true,
		AggregateRowVersion: i64(3), Payload: map[string]any{"evidence_ref": "ev-1"}})
	for k, want := range map[string]string{"aggregaterowversion": "3", "effectiveatstate": "UNKNOWN", "jurisdictionstate": "NOT_CONFIGURED",
		"profilestate": "NOT_CONFIGURED", "evidencestate": "REFERENCED", "evidenceref": "ev-1", "causationid": "corr-1", "causation_id": "corr-1"} {
		if got := a10Member(raw, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"effectiveat", "jurisdiction", "profileversion", "aggregateid", "aggregateversion"} {
		if a10Member(raw, k) != "" {
			t.Errorf("%s must not be invented", k)
		}
	}
	if vr := eventingenvelope.ValidateLegal(raw, eventingenvelope.LegalOptions{}); !vr.OK() {
		t.Errorf("complete event reported malformed: %+v", vr)
	}
	// No evidence reference in the payload: NOT_CHECKED, not invented.
	raw = a10Build(t, "corporate_action.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", LegalContext: true, AggregateRowVersion: i64(1), Payload: map[string]any{"x": 1}})
	if a10Member(raw, "evidencestate") != "NOT_CHECKED" || a10Member(raw, "evidenceref") != "" {
		t.Errorf("evidence: %s", raw)
	}
}

func TestA10_TenantWideEventsCarryNoLegalContextAndNoEntity(t *testing.T) {
	raw := a10Build(t, "tenant_containment.engaged", events.PublishParams{ActionID: "", ActorID: "u", CorrelationID: "c", Payload: map[string]any{"tenant_switch_id": "tcsw-1"}})
	m := mustMembers(raw)
	for _, k := range []string{"legalentityid", "legal_entity_id", "aggregaterowversion", "effectiveatstate"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s must be absent on a tenant-wide event", k)
		}
	}
}

func TestA10_PublicationValidation_ReportOnlyByDefault_EnforcedByFlag(t *testing.T) {
	// No correlation, no row version: malformed.
	bad := a10Build(t, "corporate_action.created", events.PublishParams{LegalEntityID: "le-1", LegalContext: true, Payload: map[string]any{"x": 1}})
	good := a10Build(t, "corporate_action.created", events.PublishParams{LegalEntityID: "le-1", CorrelationID: "c", LegalContext: true, AggregateRowVersion: i64(1), Payload: map[string]any{"x": 1}})
	// Written before A10 (or not taking part): none of the attributes.
	plain := a10Build(t, "tenant_containment.engaged", events.PublishParams{Payload: map[string]any{"tenant_switch_id": "tcsw-1"}})

	deliver := func(raw []byte) (*a10Writer, error) {
		w := &a10Writer{}
		return w, events.NewKafkaPublisherWithWriter(w, "topic", zap.NewNop()).PublishOutbox(context.Background(), "id-1", "act-1", raw)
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
	if w, err := deliver(plain); err != nil || len(w.msgs) != 1 {
		t.Fatalf("an event without A10 attributes must still be delivered: %v", err)
	}
}

func TestF6_DueSoonEventTypesAreCanonical(t *testing.T) {
	for legacy, want := range map[string]string{
		"containment.switch.review_due_soon": "com.zoikosuite.legal.share-filing-containment-switch.review-due-soon",
		"tenant_containment.review_due_soon": "com.zoikosuite.legal.corporate-tenant-containment.review-due-soon",
	} {
		if got, ok := events.CanonicalType(legacy); !ok || got != want {
			t.Errorf("%s -> %q (%v), want %q", legacy, got, ok, want)
		}
	}
}
