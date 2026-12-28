package events

import (
	"encoding/json"
	"errors"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

func build(t *testing.T, v any) map[string]any {
	t.Helper()
	SetResidencyRegion("eu")
	b, err := BuildEnvelope(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func rowVersion(n int64) *int64 { return &n }

func TestA10_ContractEventCarriesLegalContext(t *testing.T) {
	ev := NewEvent("e1", PublishParams{EventType: "contract.approved", ContractID: "c1", TenantID: "t1", LegalEntityID: "le1",
		ActorID: "a1", CorrelationID: "corr1", AggregateRowVersion: rowVersion(4), Payload: map[string]any{"x": 1}})
	m := build(t, ev)
	if m["aggregaterowversion"] != float64(4) || m["causationid"] != "corr1" || m["effectiveatstate"] != "UNKNOWN" ||
		m["jurisdictionstate"] != "NOT_CONFIGURED" || m["profilestate"] != "NOT_CONFIGURED" || m["evidencestate"] != "NOT_CHECKED" {
		t.Fatalf("unexpected legal context: %v", m)
	}
	if _, ok := m["aggregateversion"]; ok {
		t.Fatal("row_version must not travel as aggregateversion")
	}
}

func TestA10_UnknownVersionIsAbsentNotInvented(t *testing.T) {
	m := build(t, NewEvent("e1", PublishParams{EventType: "contract.approved", ContractID: "c1", TenantID: "t1", Payload: 1}))
	if _, ok := m["aggregaterowversion"]; ok {
		t.Fatal("aggregaterowversion must be absent when unknown")
	}
}

func TestA10_EvidenceReferencedFromPayload(t *testing.T) {
	m := build(t, NewEvent("e1", PublishParams{EventType: "contract.approved", ContractID: "c1", TenantID: "t1",
		Payload: map[string]any{"evidence_ref": "ev-9"}}))
	if m["evidencestate"] != "REFERENCED" || m["evidenceref"] != "ev-9" {
		t.Fatalf("evidence: %v", m)
	}
}

func TestA10_IPAndMatterEvents(t *testing.T) {
	ip := build(t, NewIPEvent("e1", "ip.registered", "a1", "t1", "le1", "u", "corr", 1).WithRowVersion(rowVersion(2)))
	mt := build(t, NewMatterEvent("e2", "matter.opened", "m1", "t1", "le1", "u", "corr", 1).WithRowVersion(rowVersion(3)))
	if ip["aggregaterowversion"] != float64(2) || mt["aggregaterowversion"] != float64(3) {
		t.Fatalf("ip %v matter %v", ip["aggregaterowversion"], mt["aggregaterowversion"])
	}
}

func TestA10_WireUnchangedOutsideNewMembers(t *testing.T) {
	m := build(t, NewEvent("e1", PublishParams{EventType: "contract.approved", ContractID: "c1", TenantID: "t1", LegalEntityID: "le1"}))
	for _, k := range []string{"event_id", "event_type", "contract_id", "tenant_id", "legal_entity_id", "payload"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("legacy member %s lost", k)
		}
	}
	if _, ok := m["causation_id"]; ok {
		t.Fatal("causation_id appears without a correlation")
	}
}

func rendered(t *testing.T, v any) []byte {
	t.Helper()
	SetResidencyRegion("eu")
	b, err := BuildEnvelope(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestA10_StrictQuarantinesMalformedAsMalformedEvent(t *testing.T) {
	defer SetStrictPayload(false)
	// no correlation, no row version: malformed
	bad := rendered(t, NewEvent("e1", PublishParams{EventType: "contract.approved", ContractID: "c1", TenantID: "t1", LegalEntityID: "le1", ActorID: "a"}))
	SetStrictPayload(false)
	if err := checkPublication(nil, "o1", bad); err != nil {
		t.Fatalf("report mode must deliver: %v", err)
	}
	SetStrictPayload(true)
	err := checkPublication(nil, "o1", bad)
	if err == nil || !outbox.IsPermanent(err) {
		t.Fatalf("strict mode must refuse permanently, got %v", err)
	}
	var _ = errors.Unwrap(err)
	good := rendered(t, NewEvent("e2", PublishParams{EventType: "contract.approved", ContractID: "c1", TenantID: "t1", LegalEntityID: "le1",
		ActorID: "a", CorrelationID: "corr", AggregateRowVersion: rowVersion(1)}))
	if err := checkPublication(nil, "o2", good); err != nil {
		t.Fatalf("well-formed event refused: %v", err)
	}
}

func TestA10_PreA10RowIsDeliveredEvenWhenStrict(t *testing.T) {
	defer SetStrictPayload(false)
	SetStrictPayload(true)
	if err := checkPublication(nil, "o", []byte(`{"specversion":"1.0","id":"x","type":"t"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestA10_TenantLevelEventNeedsNoLegalEntity(t *testing.T) {
	defer SetStrictPayload(false)
	SetStrictPayload(true)
	// tenant-wide containment: no legal entity by design, none invented; it is still held to the other rules.
	ev := NewEvent("e1", PublishParams{EventType: "tenant_containment.engaged", TenantID: "t1", ActorID: "a", CorrelationID: "c",
		AggregateRowVersion: rowVersion(1), Payload: map[string]any{"tenant_switch_id": "s1"}})
	b := rendered(t, ev)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["legalentityid"]; ok {
		t.Fatal("a legal entity was invented")
	}
	if err := checkPublication(nil, "o", b); err != nil {
		t.Fatalf("tenant-level event refused for the entity it does not have: %v", err)
	}
	// a per-entity aggregate still needs one
	per := rendered(t, NewEvent("e2", PublishParams{EventType: "contract.approved", ContractID: "c1", TenantID: "t1", ActorID: "a",
		CorrelationID: "c", AggregateRowVersion: rowVersion(1)}))
	if err := checkPublication(nil, "o", per); err == nil {
		t.Fatal("per-entity event without legalentityid must be malformed")
	}
}
