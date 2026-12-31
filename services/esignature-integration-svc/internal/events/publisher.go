package events

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	kafka "github.com/segmentio/kafka-go"
	eventingenvelope "zoiko.io/eventing/envelope"
	"go.uber.org/zap"
)

// Event is this platform's event contract (Doc 03 §19): every published
// event must carry event name, event version, timestamp, tenant ID, legal
// entity ID, jurisdiction context, actor ID, correlation ID, source
// service, and payload schema version. domain.SignatureEnvelope carries a
// real LegalEntityID but no jurisdiction or actor field, so actor_id is
// threaded through explicitly from each handler's already-verified
// principalID.
type Event struct {
	EventID      string `json:"event_id"`
	EventType    string `json:"event_type"`
	EventVersion string `json:"event_version"`
	// SchemaVersion is the field the platform audit consumer (audit-event-store-svc)
	// requires; EventVersion is kept for existing consumers. Same value.
	SchemaVersion string      `json:"schema_version"`
	SourceService string      `json:"source_service"`
	AggregateID   string      `json:"aggregate_id"`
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
	AggregateID   string
	TenantID      string
	LegalEntityID string
	ActorID       string
	CorrelationID string
	// CausationID is the id of what caused the event: an inbound event id, or (when empty) the correlation id of the
	// command that triggered it.
	CausationID string
	// AggregateRowVersion is the row_version of the aggregate AggregateID names after the write; nil when unknown.
	// EffectiveAt is the domain effective time of a certifying event; nil when unknown.
	AggregateRowVersion *int64
	EffectiveAt         *time.Time
	Payload       interface{}
}

// Publisher is the interface for emitting domain events.
type Publisher interface {
	Publish(ctx context.Context, params PublishParams) error
}

// MessageWriter is the one method KafkaPublisher needs from *kafka.Writer.
// Narrowed to an interface purely so publisher_test.go can assert envelope
// content without a live broker.
type MessageWriter interface {
	WriteMessages(ctx context.Context, msgs ...kafka.Message) error
}

// KafkaPublisher publishes events onto the Kafka event backbone. Prior to
// this fix it only logged "event published" and never actually wrote to
// Kafka — every event this service claimed to emit was silently dropped.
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

func (p *KafkaPublisher) Publish(ctx context.Context, params PublishParams) error {
	evt := Event{
		// A fresh UUID per publish, not a deterministic string — see
		// docs/architecture/known-gaps.md's event_id collision writeup.
		EventID:       "evt-" + uuid.New().String(),
		EventType:     params.EventType,
		EventVersion:  "1.0",
		SchemaVersion: "1.0",
		SourceService: "esignature-integration-svc",
		AggregateID:   params.AggregateID,
		TenantID:      params.TenantID,
		LegalEntityID: params.LegalEntityID,
		ActorID:       params.ActorID,
		CorrelationID: params.CorrelationID,
		CausationID:   firstNonEmpty(params.CausationID, params.CorrelationID),
		OccurredAt:    time.Now().UTC(),
		Payload:       params.Payload,
		legal:         legalFacts{aggregateID: params.AggregateID, rowVersion: params.AggregateRowVersion, effectiveAt: params.EffectiveAt},
	}
	data, err := json.Marshal(Canonical(evt))
	if err != nil {
		return err
	}
	err = p.writer.WriteMessages(ctx, kafka.Message{
		Key:   []byte(params.AggregateID),
		Value: data,
	})
	if err != nil {
		if p.logger != nil {
			p.logger.Warn("kafka publish failed — event dropped", zap.String("event_type", params.EventType), zap.Error(err))
		}
		return err
	}
	if p.logger != nil {
		p.logger.Info("event published", zap.String("event_type", params.EventType), zap.String("topic", p.topic))
	}
	return nil
}

// MockPublisher is a test/dry-run double that records published events
// in-memory instead of writing to Kafka.
type MockPublisher struct {
	Events []PublishParams
}

func NewMockPublisher() *MockPublisher {
	return &MockPublisher{Events: make([]PublishParams, 0)}
}

func (m *MockPublisher) Publish(ctx context.Context, params PublishParams) error {
	m.Events = append(m.Events, params)
	return nil
}

// NewOutboxEvent builds the envelope for one event that is written to the transactional outbox. outboxEventID is the
// outbox row id: event_id is "evt-"+outboxEventID, so it is stable across every delivery retry and a consumer can
// de-duplicate on it (delivery is at-least-once, never exactly-once).
func NewOutboxEvent(outboxEventID string, params PublishParams) Event {
	return Event{
		EventID:       "evt-" + outboxEventID,
		EventType:     params.EventType,
		EventVersion:  "1.0",
		SchemaVersion: "1.0",
		SourceService: "esignature-integration-svc",
		AggregateID:   params.AggregateID,
		TenantID:      params.TenantID,
		LegalEntityID: params.LegalEntityID,
		ActorID:       params.ActorID,
		CorrelationID: params.CorrelationID,
		CausationID:   firstNonEmpty(params.CausationID, params.CorrelationID),
		OccurredAt:    time.Now().UTC(),
		Payload:       params.Payload,
		legal:         legalFacts{aggregateID: params.AggregateID, rowVersion: params.AggregateRowVersion, effectiveAt: params.EffectiveAt},
	}
}

// PublishOutbox publishes one already-built envelope. The stable outbox event id travels as the X-Event-ID header
// across every retry. A failure is RETURNED so the relay keeps the row and retries it.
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
		if p.logger != nil {
			p.logger.Warn("outbox kafka write failed", zap.String("outbox_event_id", outboxEventID), zap.String("topic", p.topic), zap.Error(err))
		}
		return fmt.Errorf("kafka write: %w", err)
	}
	return nil
}
