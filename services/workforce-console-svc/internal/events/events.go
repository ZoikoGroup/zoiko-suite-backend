// Package events builds the platform event envelope (Doc 03 section 19) for the
// register's three facts. Events are not published here: the store writes the
// built envelope to the transactional outbox in the same transaction as the
// state change, and internal/outbox delivers it, so a broker outage delays an
// event but never loses it.
package events

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"zoiko.io/workforce-console-svc/internal/domain"
)

const (
	TypeRegistered   = "workforce.action.registered"
	TypeAssigned     = "workforce.action.assigned"
	TypeTransitioned = "workforce.action.transitioned"
)

type envelope struct {
	EventID       string          `json:"event_id"`
	EventType     string          `json:"event_type"`
	EventVersion  string          `json:"event_version"`
	EmittedAt     time.Time       `json:"emitted_at"`
	SchemaVersion string          `json:"schema_version"`
	SourceService string          `json:"source_service"`
	TenantID      string          `json:"tenant_id,omitempty"`
	LegalEntityID string          `json:"legal_entity_id,omitempty"`
	ActorID       string          `json:"actor_id,omitempty"`
	CorrelationID string          `json:"correlation_id"`
	Payload       json.RawMessage `json:"payload"`
}

// Build returns the serialized envelope for a receipt. The payload carries
// identifiers and states only: no title, no reason, no evidence text, so the
// event stream never holds personal HR content (AT-16).
func Build(eventType string, a domain.Action, r domain.Receipt) ([]byte, error) {
	payload := map[string]any{
		"action_id":         a.ActionID,
		"action_type":       a.ActionType,
		"source_service":    a.SourceService,
		"source_ref":        a.SourceRef,
		"receipt_id":        r.ReceiptID,
		"to_state":          r.ToState,
		"resulting_version": r.ResultingVersion,
		"policy_version":    r.PolicyVersion,
		"occurred_at":       r.OccurredAt,
	}
	if r.FromState != nil {
		payload["from_state"] = *r.FromState
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{
		EventID:       "evt-" + uuid.NewString(),
		EventType:     eventType,
		EventVersion:  "1.0",
		EmittedAt:     time.Now().UTC(),
		SchemaVersion: "1.0",
		SourceService: "workforce-console-svc",
		TenantID:      a.TenantID,
		LegalEntityID: a.LegalEntityID,
		ActorID:       r.ActorID,
		CorrelationID: r.CorrelationID,
		Payload:       raw,
	})
}

// Handoff events (journey J06). The consumer reads these to know what to check
// and answer; they are the only thing a consumer is told.
const (
	TypeHandoffRequested    = "workforce.handoff.requested"
	TypeHandoffAcknowledged = "workforce.handoff.acknowledged"
	TypeHandoffRejected     = "workforce.handoff.rejected"
)

// BuildHandoff returns the serialized envelope for a handoff receipt. Like Build
// it carries identifiers and states only; the employee is a UUID, never a name.
// A retry is announced again as a "requested" event with a higher attempt, so a
// consumer treats it as a fresh instruction and answers it idempotently.
func BuildHandoff(eventType string, h domain.Handoff, r domain.HandoffReceipt) ([]byte, error) {
	payload := map[string]any{
		"handoff_id":        h.HandoffID,
		"action_id":         h.ActionID,
		"action_type":       h.ActionType,
		"destination":       h.Destination,
		"source_event_id":   h.SourceEventID,
		"action_version":    h.ActionVersion,
		"handoff_state":     h.State,
		"attempt":           h.Attempts,
		"receipt_id":        r.ReceiptID,
		"resulting_version": r.ResultingVersion,
		"policy_version":    r.PolicyVersion,
		"occurred_at":       r.OccurredAt,
	}
	if h.EmployeeID != nil {
		payload["employee_id"] = *h.EmployeeID
	}
	if r.ReasonCode != nil {
		payload["reason_code"] = *r.ReasonCode
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{
		EventID:       "evt-" + uuid.NewString(),
		EventType:     eventType,
		EventVersion:  "1.0",
		EmittedAt:     time.Now().UTC(),
		SchemaVersion: "1.0",
		SourceService: "workforce-console-svc",
		TenantID:      h.TenantID,
		LegalEntityID: h.LegalEntityID,
		ActorID:       r.ActorID,
		CorrelationID: r.CorrelationID,
		Payload:       raw,
	})
}
