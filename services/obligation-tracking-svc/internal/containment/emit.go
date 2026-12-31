package containment

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/obligation-tracking-svc/internal/events"
	"zoiko.io/obligation-tracking-svc/internal/outbox"
)

// emit writes the monitoring event into the transactional outbox, in the transaction of the change itself, so a switch
// that engaged always has its event and a rolled-back change has none.
func emit(ctx context.Context, tx pgx.Tx, eventType string, sw *Switch, a Audit) error {
	id := uuid.NewString()
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "dispute_containment_switch", AggregateID: sw.SwitchID, EventType: eventType,
		TenantID: sw.TenantID, LegalEntityID: sw.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: sw.TenantID, LegalEntityID: sw.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, AggregateRowVersion: rowVersionPtr(sw.RowVersion), Payload: sw,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// emitTenant is emit for a tenant-wide switch (L21): same outbox, same transaction. A tenant-wide switch has no legal
// entity, so the event and the outbox row carry none.
func emitTenant(ctx context.Context, tx pgx.Tx, eventType string, sw *TenantSwitch, a Audit) error {
	id := uuid.NewString()
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "obligation_tenant_containment", AggregateID: sw.TenantSwitchID, EventType: eventType,
		TenantID: sw.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: sw.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, AggregateRowVersion: rowVersionPtr(sw.RowVersion), Payload: sw,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// rowVersionPtr is a switch's row_version for the A10 event context; nil (unknown) when it is not a real version.
func rowVersionPtr(n int64) *int64 {
	if n < 1 {
		return nil
	}
	return &n
}
