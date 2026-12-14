package events

import "time"

// MatterEvent is the envelope of a legal matter event. It mirrors ContractEvent but names the matter, so a
// consumer does not read a matter id out of a field called contract_id.
type MatterEvent struct {
	EventID       string      `json:"event_id"`
	EventType     string      `json:"event_type"`
	EventVersion  string      `json:"event_version"`
	SchemaVersion string      `json:"schema_version"`
	SourceService string      `json:"source_service"`
	MatterID      string      `json:"matter_id"`
	TenantID      string      `json:"tenant_id"`
	LegalEntityID string      `json:"legal_entity_id,omitempty"`
	ActorID       string      `json:"actor_id,omitempty"`
	CorrelationID string      `json:"correlation_id,omitempty"`
	OccurredAt    time.Time   `json:"occurred_at"`
	Payload       interface{} `json:"payload"`
}

// NewMatterEvent builds the envelope for one matter event; eventID is the outbox row id so it is stable across retries.
func NewMatterEvent(eventID, eventType, matterID, tenantID, legalEntityID, actorID, correlationID string, payload interface{}) MatterEvent {
	return MatterEvent{
		EventID: eventID, EventType: eventType, EventVersion: "1.0", SchemaVersion: "1.0", SourceService: SourceService,
		MatterID: matterID, TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: actorID,
		CorrelationID: correlationID, OccurredAt: time.Now().UTC(), Payload: payload,
	}
}
