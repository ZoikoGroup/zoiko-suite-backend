// Package events defines this service's event envelope and delivers it to Kafka.
//
// Events are NOT published from the request path. The store builds the
// envelope (NewEvent) and writes it to the transactional outbox
// (internal/outbox) in the same transaction as the state change; the outbox
// Relay calls PublishOutbox to deliver it, retrying on failure. The previous
// publish after commit ignored the broker's answer, so an outage silently lost
// the only notice of a committed change.
package events

import (
	"context"
	"fmt"
	"time"

	kafka "github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"
)

// SourceService is the source_service stamped on every event.
const SourceService = "corporate-actions-svc"

// Event is this platform's event contract (Doc 03 §19): every published
// event must carry event name, event version, timestamp, tenant ID, legal
// entity ID, jurisdiction context, actor ID, correlation ID, source
// service, and payload schema version. Jurisdiction is correctly omitted:
// the records this service holds carry no jurisdiction field to source it from.
//
// The envelope is unchanged from the fire-and-forget publisher; action_id
// remains the aggregate id (the Kafka key) whatever the aggregate is.
type Event struct {
	EventID       string      `json:"event_id"`
	EventType     string      `json:"event_type"`
	EventVersion  string      `json:"event_version"`
	SchemaVersion string      `json:"schema_version"`
	SourceService string      `json:"source_service"`
	ActionID      string      `json:"action_id"`
	TenantID      string      `json:"tenant_id"`
	LegalEntityID string      `json:"legal_entity_id,omitempty"`
	ActorID       string      `json:"actor_id,omitempty"`
	CorrelationID string      `json:"correlation_id,omitempty"`
	// CausationID: additive member, written only for an event that takes part in A10 (see PublishParams.LegalContext).
	CausationID string `json:"causation_id,omitempty"`
	OccurredAt    time.Time   `json:"occurred_at"`
	Payload       interface{} `json:"payload"`

	// legal is the A10 context for the canonical envelope; nil = the event does not take part. Not part of the legacy wire shape.
	legal *legalFacts
}

// PublishParams carries the envelope-level fields a call site supplies,
// alongside the payload-level business object.
type PublishParams struct {
	EventType     string
	ActionID      string
	TenantID      string
	LegalEntityID string
	ActorID       string
	CorrelationID string
	// LegalContext opts the event into the A10 attributes (aggregaterowversion, causation, typed states). False renders the
	// envelope exactly as before.
	LegalContext bool
	// CausationID is what caused the event; empty means the correlation id of the triggering command. Used only with LegalContext.
	CausationID string
	// AggregateRowVersion is the row_version of the aggregate the event describes, after the write; nil when unknown.
	AggregateRowVersion *int64
	Payload       interface{}
}

// NewEvent builds the envelope for one event. eventID must be unique per
// event; the outbox row id is used, so the id is stable across delivery
// retries (a fresh id per attempt would defeat consumer de-duplication).
func NewEvent(eventID string, p PublishParams) Event {
	ev := Event{
		EventID:       eventID,
		EventType:     p.EventType,
		EventVersion:  "1.0",
		SchemaVersion: "1.0",
		SourceService: SourceService,
		ActionID:      p.ActionID,
		TenantID:      p.TenantID,
		LegalEntityID: p.LegalEntityID,
		ActorID:       p.ActorID,
		CorrelationID: p.CorrelationID,
		OccurredAt:    time.Now().UTC(),
		Payload:       p.Payload,
	}
	if p.LegalContext {
		ev.CausationID = firstNonEmpty(p.CausationID, p.CorrelationID)
		ev.legal = &legalFacts{rowVersion: p.AggregateRowVersion}
	}
	return ev
}

// MessageWriter is the one method KafkaPublisher needs from *kafka.Writer.
// Narrowed to an interface purely so publisher_test.go can assert envelope
// content without a live broker.
type MessageWriter interface {
	WriteMessages(ctx context.Context, msgs ...kafka.Message) error
}

// KafkaPublisher delivers outbox rows to a Kafka topic.
type KafkaPublisher struct {
	writer MessageWriter
	topic  string
	logger *zap.Logger
}

func NewKafkaPublisher(brokers []string, topic string, logger *zap.Logger) *KafkaPublisher {
	w := &kafka.Writer{
		Addr:                   kafka.TCP(brokers...),
		Topic:                  topic,
		Balancer:               &kafka.LeastBytes{},
		AllowAutoTopicCreation: true,
	}
	return &KafkaPublisher{writer: w, topic: topic, logger: logger}
}

// NewKafkaPublisherWithWriter is NewKafkaPublisher but with a
// caller-supplied MessageWriter, used by tests to substitute a fake.
func NewKafkaPublisherWithWriter(writer MessageWriter, topic string, logger *zap.Logger) *KafkaPublisher {
	return &KafkaPublisher{writer: writer, topic: topic, logger: logger}
}

// PublishOutbox publishes one already-built envelope, keyed by the aggregate
// id as before. The stable outbox event id travels as the X-Event-ID header
// across every retry so consumers can de-duplicate at-least-once delivery.
// A failure is RETURNED (the relay keeps the row and retries); it is never
// swallowed.
func (p *KafkaPublisher) PublishOutbox(ctx context.Context, outboxEventID, aggregateID string, payload []byte) error {
	// The outbox holds JSONB, which re-orders keys: re-hash what is delivered.
	payload = eventingenvelope.Reseal(payload)
	if err := checkPublication(p.logger, outboxEventID, payload); err != nil {
		return err
	}
	err := p.writer.WriteMessages(ctx, kafka.Message{
		Key:     []byte(aggregateID),
		Value:   payload,
		Headers: []kafka.Header{{Key: "X-Event-ID", Value: []byte(outboxEventID)}},
	})
	if err != nil {
		p.logger.Warn("outbox kafka write failed",
			zap.String("outbox_event_id", outboxEventID), zap.String("topic", p.topic), zap.Error(err))
		return fmt.Errorf("kafka write: %w", err)
	}
	return nil
}
