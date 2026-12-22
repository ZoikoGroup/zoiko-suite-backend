// Package outbox implements the transactional outbox for this service.
//
// An event is INSERTed into outbox_events inside the SAME transaction as the
// state change it describes (Insert takes the caller's pgx.Tx), so the change
// and the notice that it happened commit or roll back together. The Relay then
// drains unpublished rows to Kafka with FOR UPDATE SKIP LOCKED: delivery may
// fail and be retried (at-least-once), the fact is never lost, and a failed
// broker never fails or silently swallows a business command — which is what
// the previous fire-and-forget publish after commit did.
//
// This file is deliberately free of service-specific imports so the same
// package can be copied verbatim into sibling services. Pattern:
// purchase-request-svc/internal/outbox (tenant_id is TEXT in this service).
package outbox

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)


// Event is one row to be written inside a domain transaction. Payload is the
// complete message published to Kafka (the service's event envelope).
type Event struct {
	OutboxEventID string
	AggregateType string
	AggregateID   string
	EventType     string
	TenantID      string
	LegalEntityID string
	ActorID       string
	CorrelationID string
	Payload       any
}

// Insert writes e using the caller's transaction. It MUST be called inside the
// transaction that applies the business mutation.
func Insert(ctx context.Context, tx pgx.Tx, e Event) error {
	if tx == nil {
		return fmt.Errorf("outbox insert: transaction is nil")
	}
	if e.TenantID == "" {
		return fmt.Errorf("outbox insert: tenant_id is required")
	}
	if e.OutboxEventID == "" {
		e.OutboxEventID = uuid.NewString()
	}
	payload, err := json.Marshal(e.Payload)
	if err != nil {
		return fmt.Errorf("marshal outbox payload: %w", err)
	}
	var corr, actor *string
	if e.CorrelationID != "" {
		corr = &e.CorrelationID
	}
	if e.ActorID != "" {
		actor = &e.ActorID
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO outbox_events (
			outbox_event_id, aggregate_type, aggregate_id, event_type,
			tenant_id, legal_entity_id, actor_id, correlation_id, payload
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		e.OutboxEventID, e.AggregateType, e.AggregateID, e.EventType,
		e.TenantID, e.LegalEntityID, actor, corr, payload); err != nil {
		return fmt.Errorf("insert outbox event: %w", err)
	}
	return nil
}

// Publisher is the narrow interface the Relay needs to emit to Kafka. It must
// return the real delivery error so the relay knows whether to mark a row.
type Publisher interface {
	PublishOutbox(ctx context.Context, outboxEventID, aggregateID string, payload []byte) error
}

// PgxPool is the database surface the Relay needs.
type PgxPool interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

