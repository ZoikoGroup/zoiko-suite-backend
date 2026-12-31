package containment

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/events"
	"zoiko.io/board-resolutions-svc/internal/outbox"
)

// emit writes the monitoring event into the transactional outbox, in the transaction of the change itself, so a switch
// that engaged always has its event and a rolled-back change has none. The outbox id is the event id ("evt-"+id), so
// every redelivery of the row carries the same event_id.
func emit(ctx context.Context, tx pgx.Tx, eventType string, sw *Switch, a Audit) error {
	id := uuid.NewString()
	body, err := json.Marshal(events.Canonical(events.NewEvent("evt-"+id, events.PublishParams{
		EventType: eventType, EntityID: sw.SwitchID, TenantID: sw.TenantID, LegalEntityID: sw.LegalEntityID,
		ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: sw,
	})))
	if err != nil {
		return fmt.Errorf("build %s event: %w", eventType, err)
	}
	if _, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: events.AggregateType(eventType), AggregateID: sw.SwitchID, EventType: eventType,
		TenantID: sw.TenantID, LegalEntityID: sw.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: json.RawMessage(body),
	}); err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// emitTenant is emit for a tenant-wide switch (L21): same outbox, same transaction. A tenant-wide switch has no legal
// entity, so the event and the outbox row carry none.
func emitTenant(ctx context.Context, tx pgx.Tx, eventType string, sw *TenantSwitch, a Audit) error {
	id := uuid.NewString()
	body, err := json.Marshal(events.Canonical(events.NewEvent("evt-"+id, events.PublishParams{
		EventType: eventType, EntityID: sw.TenantSwitchID, TenantID: sw.TenantID,
		ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: sw,
	})))
	if err != nil {
		return fmt.Errorf("build %s event: %w", eventType, err)
	}
	if _, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: events.AggregateType(eventType), AggregateID: sw.TenantSwitchID, EventType: eventType,
		TenantID: sw.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: json.RawMessage(body),
	}); err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}
