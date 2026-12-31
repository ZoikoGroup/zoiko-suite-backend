package events

import "time"

// IPEvent is the envelope of an IP register event.
type IPEvent struct {
	EventID       string      `json:"event_id"`
	EventType     string      `json:"event_type"`
	EventVersion  string      `json:"event_version"`
	SchemaVersion string      `json:"schema_version"`
	SourceService string      `json:"source_service"`
	AssetID       string      `json:"asset_id"`
	TenantID      string      `json:"tenant_id"`
	LegalEntityID string      `json:"legal_entity_id,omitempty"`
	ActorID       string      `json:"actor_id,omitempty"`
	CorrelationID string      `json:"correlation_id,omitempty"`
	// CausationID: additive member, absent when no correlation is known.
	CausationID string `json:"causation_id,omitempty"`
	OccurredAt    time.Time   `json:"occurred_at"`
	Payload       interface{} `json:"payload"`

	// legal is the A10 context for the canonical envelope; it is not part of the legacy wire shape.
	legal legalFacts
}

// NewIPEvent builds the envelope for one IP register event; eventID is the outbox row id so it is stable across retries.
func NewIPEvent(eventID, eventType, assetID, tenantID, legalEntityID, actorID, correlationID string, payload interface{}) IPEvent {
	return IPEvent{
		EventID: eventID, EventType: eventType, EventVersion: "1.0", SchemaVersion: "1.0", SourceService: SourceService,
		AssetID: assetID, TenantID: tenantID, LegalEntityID: legalEntityID, ActorID: actorID,
		CorrelationID: correlationID, CausationID: correlationID, OccurredAt: time.Now().UTC(), Payload: payload,
	}
}

// WithRowVersion states the row_version of the aggregate the event describes, read after the write (nil: unknown).
func (e IPEvent) WithRowVersion(v *int64) IPEvent { e.legal.rowVersion = v; return e }
