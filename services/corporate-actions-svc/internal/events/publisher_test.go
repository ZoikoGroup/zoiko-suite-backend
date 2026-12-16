// Package events_test asserts the event envelope actually carries the
// fields Doc 03 §19 requires that this service has real data for
// (event_version, legal_entity_id, actor_id, correlation_id), and that a
// broker failure is returned to the outbox relay, never swallowed.
package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/events"
)

type fakeWriter struct {
	msgs []kafka.Message
	err  error
}

func (f *fakeWriter) WriteMessages(_ context.Context, msgs ...kafka.Message) error {
	if f.err != nil {
		return f.err
	}
	f.msgs = append(f.msgs, msgs...)
	return nil
}

type envelope struct {
	EventID       string `json:"event_id"`
	EventType     string `json:"event_type"`
	EventVersion  string `json:"event_version"`
	SchemaVersion string `json:"schema_version"`
	SourceService string `json:"source_service"`
	ActionID      string `json:"action_id"`
	LegalEntityID string `json:"legal_entity_id"`
	ActorID       string `json:"actor_id"`
	CorrelationID string `json:"correlation_id"`
}

func decode(t *testing.T, msg kafka.Message) envelope {
	t.Helper()
	var env envelope
	require.NoError(t, json.Unmarshal(msg.Value, &env))
	return env
}

// An executed event carries whoever EXECUTED the action and the stable id it was given.
func TestNewEvent_CarriesTheEnvelopeFields(t *testing.T) {
	ev := events.NewEvent("evt-1", events.PublishParams{
		EventType: "corporate_action.executed", ActionID: "action-1", TenantID: "tenant-1",
		LegalEntityID: "entity-1", ActorID: "executor-1", CorrelationID: "corr-1",
		Payload: map[string]string{"status": "EXECUTED"},
	})
	body, err := json.Marshal(ev)
	require.NoError(t, err)
	var env envelope
	require.NoError(t, json.Unmarshal(body, &env))
	assert.Equal(t, "evt-1", env.EventID)
	assert.Equal(t, "corporate_action.executed", env.EventType)
	assert.Equal(t, "1.0", env.EventVersion)
	assert.Equal(t, "1.0", env.SchemaVersion)
	assert.Equal(t, "corporate-actions-svc", env.SourceService)
	assert.Equal(t, "action-1", env.ActionID)
	assert.Equal(t, "entity-1", env.LegalEntityID)
	assert.Equal(t, "executor-1", env.ActorID)
	assert.Equal(t, "corr-1", env.CorrelationID)
}

// The Kafka key is the aggregate id and the outbox id travels as X-Event-ID on every retry.
func TestPublishOutbox_KeyAndEventIDHeader(t *testing.T) {
	w := &fakeWriter{}
	p := events.NewKafkaPublisherWithWriter(w, "zoiko.corporate-actions.events", zap.NewNop())
	body, _ := json.Marshal(events.NewEvent("evt-1", events.PublishParams{EventType: "corporate_record.created", ActionID: "rec-1", TenantID: "t"}))

	require.NoError(t, p.PublishOutbox(context.Background(), "outbox-1", "rec-1", body))
	require.Len(t, w.msgs, 1)
	assert.Equal(t, "rec-1", string(w.msgs[0].Key))
	require.Len(t, w.msgs[0].Headers, 1)
	assert.Equal(t, "X-Event-ID", w.msgs[0].Headers[0].Key)
	assert.Equal(t, "outbox-1", string(w.msgs[0].Headers[0].Value))
	assert.Equal(t, "corporate_record.created", decode(t, w.msgs[0]).EventType)
}

func TestPublishOutbox_ReturnsBrokerError(t *testing.T) {
	p := events.NewKafkaPublisherWithWriter(&fakeWriter{err: errors.New("broker down")}, "t", zap.NewNop())
	require.Error(t, p.PublishOutbox(context.Background(), "outbox-1", "rec-1", []byte(`{}`)))
}
