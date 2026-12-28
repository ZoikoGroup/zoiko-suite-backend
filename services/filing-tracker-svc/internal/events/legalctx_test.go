package events

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	kafka "github.com/segmentio/kafka-go"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/filing-tracker-svc/internal/outbox"
)

func render(t *testing.T, legacy any) map[string]any {
	t.Helper()
	SetResidencyRegion("test-region")
	b, err := BuildEnvelope(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func rv(n int64) *int64 { return &n }

// Without a legal context the envelope carries no A10 member and no causation_id: the wire is what it was.
func TestA10_UnsetKeepsTheWireUnchanged(t *testing.T) {
	now := time.Now()
	f := BuildEvent(PublishParams{EventType: "filing.due", FilingID: "f1", TenantID: "t", LegalEntityID: "le", CorrelationID: "c", ActorID: "a"}, "e1", now)
	m := render(t, f)
	for _, k := range []string{"aggregaterowversion", "effectiveatstate", "jurisdictionstate", "profilestate", "evidencestate", "causationid", "causation_id"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s present without a legal context", k)
		}
	}
	ev := NewContainmentEvent("e", "tenant_containment.engaged", "", "ts-1", "t", "", "a", "c", nil)
	if m := render(t, ev); m["jurisdictionstate"] != nil || m["legalentityid"] != nil {
		t.Errorf("tenant-wide event must carry no A10 context and no entity: %v", m)
	}
}

func TestA10_ContextIsTypedAndNeverInvented(t *testing.T) {
	now := time.Now()
	f := BuildEvent(PublishParams{EventType: "filing.confirmed", FilingID: "f1", TenantID: "t", LegalEntityID: "le", Jurisdiction: "XX", CorrelationID: "c", ActorID: "a"}, "e1", now).
		WithLegal(NewLegalFacts(rv(3), "ev-1"))
	m := render(t, f)
	if m["aggregaterowversion"] != float64(3) || m["causationid"] != "c" || m["jurisdiction"] != "XX" || m["jurisdictionstate"] != "KNOWN" ||
		m["effectiveatstate"] != "UNKNOWN" || m["profilestate"] != "NOT_CONFIGURED" || m["evidenceref"] != "ev-1" || m["evidencestate"] != "REFERENCED" {
		t.Fatalf("context: %v", m)
	}
	if _, ok := m["effectiveat"]; ok {
		t.Error("effectiveat must not be invented")
	}
	// no jurisdiction, no evidence, no version
	sw := NewContainmentEvent("e", "containment.switch.engaged", "sw-1", "", "t", "le", "a", "c", nil).WithLegal(NewLegalFacts(nil, ""))
	m = render(t, sw)
	if m["jurisdictionstate"] != "NOT_CONFIGURED" || m["evidencestate"] != "NOT_CHECKED" {
		t.Fatalf("context: %v", m)
	}
	if _, ok := m["aggregaterowversion"]; ok {
		t.Error("unknown version must be absent")
	}
}

type recWriter struct{ n [][]byte }

func (r *recWriter) WriteMessages(_ context.Context, m ...kafka.Message) error {
	for _, x := range m {
		r.n = append(r.n, x.Value)
	}
	return nil
}

func TestA10_StrictModeQuarantinesMalformedAndReportModeDelivers(t *testing.T) {
	now := time.Now()
	good, _ := json.Marshal(Canonical(BuildEvent(PublishParams{EventType: "filing.due", FilingID: "f1", TenantID: "t", LegalEntityID: "le", Jurisdiction: "XX", CorrelationID: "c", ActorID: "a"}, "e1", now).WithLegal(NewLegalFacts(rv(1), ""))))
	// no correlation: causation cannot be stated either
	bad, _ := json.Marshal(Canonical(BuildEvent(PublishParams{EventType: "filing.due", FilingID: "f2", TenantID: "t", LegalEntityID: "le", ActorID: "a"}, "e2", now).WithLegal(NewLegalFacts(rv(1), ""))))
	old, _ := json.Marshal(Canonical(BuildEvent(PublishParams{EventType: "filing.due", FilingID: "f3", TenantID: "t", LegalEntityID: "le", ActorID: "a"}, "e3", now)))

	w := &recWriter{}
	p := NewKafkaPublisherWithWriter(w, nil)
	t.Cleanup(func() { SetStrictPayload(false) })

	SetStrictPayload(false)
	for _, b := range [][]byte{good, bad, old} {
		if err := p.PublishOutbox(context.Background(), "o", "k", b); err != nil {
			t.Fatalf("report mode must deliver: %v", err)
		}
	}
	SetStrictPayload(true)
	if err := p.PublishOutbox(context.Background(), "o", "k", good); err != nil {
		t.Fatalf("well-formed refused: %v", err)
	}
	if err := p.PublishOutbox(context.Background(), "o", "k", old); err != nil {
		t.Fatalf("pre-A10 row must still be delivered: %v", err)
	}
	err := p.PublishOutbox(context.Background(), "o", "k", bad)
	if err == nil || !outbox.IsPermanent(err) {
		t.Fatalf("malformed must be a permanent refusal: %v", err)
	}
	if v := eventingenvelope.ValidateLegal(bad, eventingenvelope.LegalOptions{}); v.OK() {
		t.Fatal("test event was supposed to be malformed")
	}
}

// F6: the review-due-soon event types map to canonical types of this service.
func TestF6_DueSoonEventTypesAreMapped(t *testing.T) {
	for legacy, want := range map[string]string{
		"containment.switch.review_due_soon": "com.zoikosuite.legal.filing-containment.review-due-soon",
		"tenant_containment.review_due_soon": "com.zoikosuite.legal.filing-tenant-containment.review-due-soon",
	} {
		if got, ok := CanonicalType(legacy); !ok || got != want {
			t.Errorf("%s -> %q %v", legacy, got, ok)
		}
	}
}
