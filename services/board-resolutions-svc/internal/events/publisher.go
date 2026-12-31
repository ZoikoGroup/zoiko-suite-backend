package events

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	kafka "github.com/segmentio/kafka-go"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"
)

// Event is this platform's event contract (Doc 03 §19): every published
// event must carry event name, event version, timestamp, tenant ID, legal
// entity ID, jurisdiction context, actor ID, correlation ID, source
// service, and payload schema version. domain.BoardMeeting and
// domain.BoardResolution both carry real LegalEntityID and a
// CreatedBy/PassedBy actor; neither has a jurisdiction field.
type Event struct {
	EventID      string `json:"event_id"`
	EventType    string `json:"event_type"`
	EventVersion string `json:"event_version"`
	// SchemaVersion is the field the platform audit consumer (audit-event-store-svc)
	// requires; EventVersion is kept for existing consumers. Same value.
	SchemaVersion string      `json:"schema_version"`
	SourceService string      `json:"source_service"`
	EntityID      string      `json:"entity_id"`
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
	EntityID      string
	TenantID      string
	LegalEntityID string
	ActorID       string
	CorrelationID string
	// CausationID is the id of what caused the event: an inbound event id, or (when empty) the correlation id of the
	// command that triggered it.
	CausationID string
	// AggregateRowVersion, EffectiveAt: see domain.AggregateRowVersion / AggregateEffectiveAt; nil when unknown.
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

type KafkaPublisher struct {
	writer MessageWriter
	topic  string
	logger *zap.Logger
}

func NewKafkaPublisher(brokers []string, topic string, logger *zap.Logger) *KafkaPublisher {
	var w MessageWriter
	// An explicitly empty KAFKA_BROKERS means "no broker": publish in dry mode
	// rather than blocking every write on a dial to a broker that is not there.
	if len(brokers) > 0 {
		w = &kafka.Writer{
			Addr:                   kafka.TCP(brokers...),
			Topic:                  topic,
			Balancer:               &kafka.LeastBytes{},
			AllowAutoTopicCreation: true,
			// kafka-go's default is 1s, and WriteMessages is synchronous — so
			// every meeting, resolution, vote and pass paid a wasted second
			// inside the request, waiting out a batch window for a single
			// message. Platform-wide value, same as the other gap-closed
			// services.
			BatchTimeout: 10 * time.Millisecond,
		}
	}
	return &KafkaPublisher{writer: w, topic: topic, logger: logger}
}

// NewKafkaPublisherWithWriter is NewKafkaPublisher but with a
// caller-supplied MessageWriter — used by tests to substitute a fake.
func NewKafkaPublisherWithWriter(writer MessageWriter, topic string, logger *zap.Logger) *KafkaPublisher {
	return &KafkaPublisher{writer: writer, topic: topic, logger: logger}
}

// Close flushes and releases the writer. Without it, messages sitting in the
// batch window at shutdown were simply lost.
func (p *KafkaPublisher) Close() error {
	if closer, ok := p.writer.(*kafka.Writer); ok && closer != nil {
		return closer.Close()
	}
	return nil
}

// Publish emits one domain event.
//
// It used to swallow the write error and return nil unconditionally, so the
// caller could not have reacted even if it had checked — and every caller
// discarded the result anyway. Now a failed publish is a returned error, and
// the handler logs it as a dropped event.
func (p *KafkaPublisher) Publish(ctx context.Context, params PublishParams) error {
	// Direct (non-outbox) publish: kept only as the fallback for a write path that did not stage its event in
	// the transaction. Its id is fresh per call, as before.
	evt := NewEvent("evt-"+uuid.New().String(), params)
	data, err := json.Marshal(Canonical(evt))
	if err != nil {
		return err
	}
	if p.writer == nil {
		p.logger.Info("no kafka broker configured — event logged, not published",
			zap.String("event_type", params.EventType), zap.String("entity_id", params.EntityID))
		return nil
	}
	if err := p.writer.WriteMessages(ctx, kafka.Message{
		Key:   []byte(params.EntityID),
		Value: data,
	}); err != nil {
		return fmt.Errorf("kafka write %s: %w", params.EventType, err)
	}
	return nil
}

// NewEvent builds the legacy envelope for one event. The id is supplied by the caller: the outbox uses
// "evt-" + the outbox row id, so every redelivery of the same row carries the same event_id and a consumer that
// de-duplicates on event_id drops the repeat. (Delivery is at-least-once; nothing here claims exactly-once.)
func NewEvent(eventID string, params PublishParams) Event {
	return Event{
		EventID:       eventID,
		EventType:     params.EventType,
		EventVersion:  "1.0",
		SchemaVersion: "1.0",
		SourceService: "board-resolutions-svc",
		EntityID:      params.EntityID,
		TenantID:      params.TenantID,
		LegalEntityID: params.LegalEntityID,
		ActorID:       params.ActorID,
		CorrelationID: params.CorrelationID,
		CausationID:   firstNonEmpty(params.CausationID, params.CorrelationID),
		OccurredAt:    time.Now().UTC(),
		Payload:       params.Payload,
		legal:         legalFacts{rowVersion: params.AggregateRowVersion, effectiveAt: params.EffectiveAt},
	}
}

// PublishOutbox delivers one outbox row: the envelope was built and sealed when the row was written, so it is sent as
// stored, keyed by the aggregate id. The stable outbox event id travels as the X-Event-ID header on every retry. A
// failure is RETURNED so the relay keeps the row and retries it. With no broker configured it fails rather than
// pretending: a row is never marked published when nothing was sent.
func (p *KafkaPublisher) PublishOutbox(ctx context.Context, outboxEventID, aggregateID string, payload []byte) error {
	if p.writer == nil {
		return fmt.Errorf("no kafka broker configured: outbox event %s not delivered", outboxEventID)
	}
	// The outbox holds JSONB, which re-orders keys: re-hash what is delivered.
	payload = eventingenvelope.Reseal(payload)
	if err := checkPublication(p.logger, outboxEventID, payload); err != nil {
		return err
	}
	if err := p.writer.WriteMessages(ctx, kafka.Message{
		Key:     []byte(aggregateID),
		Value:   payload,
		Headers: []kafka.Header{{Key: "X-Event-ID", Value: []byte(outboxEventID)}},
	}); err != nil {
		p.logger.Warn("outbox kafka write failed", zap.String("outbox_event_id", outboxEventID), zap.String("topic", p.topic), zap.Error(err))
		return fmt.Errorf("kafka write: %w", err)
	}
	return nil
}
