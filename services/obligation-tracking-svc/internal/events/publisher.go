package events

import (
	"context"
	"fmt"
	"time"

	kafka "github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"
)

// Event is this platform's event contract (Doc 03 §19): every published
// event must carry event name, event version, timestamp, tenant ID, legal
// entity ID, jurisdiction context, actor ID, correlation ID, source
// service, and payload schema version. Jurisdiction is correctly omitted:
// domain.Obligation has no jurisdiction field to source it from.
type Event struct {
	EventID       string      `json:"event_id"`
	EventType     string      `json:"event_type"`
	EventVersion  string      `json:"event_version"`
	SchemaVersion string      `json:"schema_version"`
	SourceService string      `json:"source_service"`
	ObligationID  string      `json:"obligation_id"`
	TenantID      string      `json:"tenant_id"`
	LegalEntityID string      `json:"legal_entity_id,omitempty"`
	ActorID       string      `json:"actor_id,omitempty"`
	CorrelationID string      `json:"correlation_id,omitempty"`
	// CausationID: additive member, absent when neither a cause nor a command correlation is known.
	CausationID string `json:"causation_id,omitempty"`
	OccurredAt    time.Time   `json:"occurred_at"`
	Payload       interface{} `json:"payload"`

	// legal is the A10 context for the canonical envelope; it is not part of the legacy wire shape.
	legal legalFacts
}

// PublishParams carries the envelope-level fields a call site supplies,
// alongside the payload-level business object.
type PublishParams struct {
	EventType     string
	ObligationID  string
	TenantID      string
	LegalEntityID string
	ActorID       string
	CorrelationID string
	// CausationID is the id of what caused the event: an inbound event id, or (when empty) the correlation id of the
	// command that triggered it.
	CausationID string
	// AggregateRowVersion: the row_version of the aggregate the event describes, after the write; nil when unknown.
	AggregateRowVersion *int64
	Payload       interface{}
}

// MessageWriter is the one method KafkaPublisher needs from *kafka.Writer.
// Narrowed to an interface purely so publisher_test.go can assert envelope
// content without a live broker.
type MessageWriter interface {
	WriteMessages(ctx context.Context, msgs ...kafka.Message) error
}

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
// caller-supplied MessageWriter — used by tests to substitute a fake.
func NewKafkaPublisherWithWriter(writer MessageWriter, topic string, logger *zap.Logger) *KafkaPublisher {
	return &KafkaPublisher{writer: writer, topic: topic, logger: logger}
}

// NewEvent builds the envelope for one event, exactly as the old direct
// Publish did, with event_id derived from the outbox row id so it is stable
// across delivery retries. The store writes it to the transactional outbox
// in the same transaction as the change it describes.
func NewEvent(outboxEventID string, params PublishParams) Event {
	return Event{
		EventID:       "evt-" + outboxEventID,
		EventType:     params.EventType,
		EventVersion:  "1.0",
		SchemaVersion: "1.0",
		SourceService: "obligation-tracking-svc",
		ObligationID:  params.ObligationID,
		TenantID:      params.TenantID,
		LegalEntityID: params.LegalEntityID,
		ActorID:       params.ActorID,
		CorrelationID: params.CorrelationID,
		CausationID:   firstNonEmpty(params.CausationID, params.CorrelationID),
		OccurredAt:    time.Now().UTC(),
		Payload:       params.Payload,
		legal:         legalFacts{rowVersion: params.AggregateRowVersion},
	}
}

// PublishOutbox publishes one already-built envelope, keyed by
// params.ObligationID as before. The stable outbox event id travels as the
// X-Event-ID header across every retry so consumers can de-duplicate
// at-least-once delivery. A failure is RETURNED (the outbox relay keeps the
// row and retries) — the old Publish logged it and returned nil, dropping
// the event.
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
