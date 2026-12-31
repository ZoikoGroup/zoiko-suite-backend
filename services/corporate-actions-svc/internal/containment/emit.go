package containment

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/outbox"
)

// emit writes the monitoring event into the transactional outbox, in the transaction of the change itself, so a switch
// that engaged always has its event and a rolled-back change has none.
func emit(ctx context.Context, tx pgx.Tx, eventType string, sw *Switch, a Audit) error {
	id := uuid.NewString()
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "share_filing_containment_switch", AggregateID: sw.SwitchID, EventType: eventType,
		TenantID: sw.TenantID, LegalEntityID: sw.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: sw.TenantID, LegalEntityID: sw.LegalEntityID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: sw,
			LegalContext: true, AggregateRowVersion: switchRowVersion(sw.RowVersion),
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// emitTenant is emit for a tenant-wide switch (L21): same outbox, same transaction. A tenant-wide switch has no legal
// entity, so the event and the outbox row carry none. The aggregate id is the tenant switch id (events/canonical.go).
func emitTenant(ctx context.Context, tx pgx.Tx, eventType string, sw *TenantSwitch, a Audit) error {
	id := uuid.NewString()
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: "corporate_tenant_containment", AggregateID: sw.TenantSwitchID, EventType: eventType,
		TenantID: sw.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: events.Canonical(events.NewEvent(id, events.PublishParams{
			EventType: eventType, TenantID: sw.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID, Payload: sw,
		})),
	})
	if err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// switchRowVersion is a switch's row_version for the A10 context; nil when it is not a real version.
func switchRowVersion(v int64) *int64 {
	if v < 1 {
		return nil
	}
	return &v
}
