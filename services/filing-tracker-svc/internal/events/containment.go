package events

import "time"

// ContainmentEvent is the envelope of an emergency-containment event (per-entity switch or L21 tenant-wide switch). Exactly
// one of SwitchID / TenantSwitchID is set; a tenant-wide switch has no legal entity.
type ContainmentEvent struct {
	EventID        string      `json:"event_id"`
	EventType      string      `json:"event_type"`
	EventVersion   string      `json:"event_version"`
	SchemaVersion  string      `json:"schema_version"`
	SourceService  string      `json:"source_service"`
	SwitchID       string      `json:"switch_id,omitempty"`
	TenantSwitchID string      `json:"tenant_switch_id,omitempty"`
	TenantID       string      `json:"tenant_id"`
	LegalEntityID  string      `json:"legal_entity_id,omitempty"`
	ActorID        string      `json:"actor_id,omitempty"`
	CorrelationID  string      `json:"correlation_id,omitempty"`
	CausationID    string      `json:"causation_id,omitempty"`
	OccurredAt     time.Time   `json:"occurred_at"`
	Payload        interface{} `json:"payload"`

	legal LegalFacts
}

// WithLegal returns the event carrying the A10 legal context (see Event.WithLegal). Only per-entity switch events are given
// one: a tenant-wide switch has no legal entity, which is never invented, so its events are left as they are.
func (e ContainmentEvent) WithLegal(f LegalFacts) ContainmentEvent {
	e.legal, e.CausationID = f, e.CorrelationID
	return e
}

// NewContainmentEvent builds the envelope for one containment event; eventID is "evt-"+the outbox row id, so it is stable
// across redelivery.
func NewContainmentEvent(eventID, eventType, switchID, tenantSwitchID, tenantID, legalEntityID, actorID, correlationID string, payload interface{}) ContainmentEvent {
	return ContainmentEvent{
		EventID: eventID, EventType: eventType, EventVersion: "1.0", SchemaVersion: "1.0", SourceService: "filing-tracker-svc",
		SwitchID: switchID, TenantSwitchID: tenantSwitchID, TenantID: tenantID, LegalEntityID: legalEntityID,
		ActorID: actorID, CorrelationID: correlationID, OccurredAt: time.Now().UTC(), Payload: payload,
	}
}
