package events

import "time"

// PermitEvent is the envelope of a permits register event.
type PermitEvent struct {
	EventID       string      `json:"event_id"`
	EventType     string      `json:"event_type"`
	EventVersion  string      `json:"event_version"`
	SchemaVersion string      `json:"schema_version"`
	SourceService string      `json:"source_service"`
	PermitID      string      `json:"permit_id"`
	TenantID      string      `json:"tenant_id"`
	LegalEntityID string      `json:"legal_entity_id,omitempty"`
	Jurisdiction  string      `json:"jurisdiction,omitempty"`
	ActorID       string      `json:"actor_id,omitempty"`
	CorrelationID string      `json:"correlation_id,omitempty"`
	CausationID   string      `json:"causation_id,omitempty"`
	OccurredAt    time.Time   `json:"occurred_at"`
	Payload       interface{} `json:"payload"`

	legal LegalFacts
}

// WithLegal returns the event carrying the A10 legal context (see Event.WithLegal).
func (e PermitEvent) WithLegal(f LegalFacts) PermitEvent {
	e.legal, e.CausationID = f, e.CorrelationID
	return e
}

// NewPermitEvent builds the envelope for one permit event; eventID is the outbox row id so it is stable across retries.
func NewPermitEvent(eventID, eventType, permitID, tenantID, legalEntityID, jurisdiction, actorID, correlationID string, payload interface{}) PermitEvent {
	return PermitEvent{
		EventID: eventID, EventType: eventType, EventVersion: "1.0", SchemaVersion: "1.0", SourceService: "filing-tracker-svc",
		PermitID: permitID, TenantID: tenantID, LegalEntityID: legalEntityID, Jurisdiction: jurisdiction, ActorID: actorID,
		CorrelationID: correlationID, OccurredAt: time.Now().UTC(), Payload: payload,
	}
}
