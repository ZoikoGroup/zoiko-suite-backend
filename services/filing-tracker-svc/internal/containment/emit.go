package containment

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/filing-tracker-svc/internal/events"
	"zoiko.io/filing-tracker-svc/internal/outbox"
)

// Outbox aggregate types of the containment events.
const (
	aggregateSwitch       = "filing_containment_switch"
	aggregateTenantSwitch = "filing_tenant_containment"
)

// emit writes the monitoring event into the transactional outbox, in the transaction of the change itself, so a switch
// that engaged always has its event and a rolled-back change has none. The outbox id is the event id ("evt-"+id), so
// every redelivery of the row carries the same event_id.
func emit(ctx context.Context, tx pgx.Tx, eventType string, sw *Switch, a Audit) error {
	return emitPayload(ctx, tx, eventType, sw, a, sw)
}

// emitPayload is emit with an explicit event payload (the switch, optionally wrapped with extra fields).
func emitPayload(ctx context.Context, tx pgx.Tx, eventType string, sw *Switch, a Audit, payload interface{}) error {
	id := uuid.NewString()
	body, err := json.Marshal(events.Canonical(events.NewContainmentEvent("evt-"+id, eventType, sw.SwitchID, "", sw.TenantID, sw.LegalEntityID,
		a.ActorID, a.CorrelationID, payload).WithLegal(events.NewLegalFacts(&sw.RowVersion, sw.evidence()))))
	if err != nil {
		return fmt.Errorf("build %s event: %w", eventType, err)
	}
	if err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggregateSwitch, AggregateID: sw.SwitchID, EventType: eventType,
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
	return emitTenantPayload(ctx, tx, eventType, sw, a, sw)
}

// emitTenantPayload is emitTenant with an explicit event payload.
func emitTenantPayload(ctx context.Context, tx pgx.Tx, eventType string, sw *TenantSwitch, a Audit, payload interface{}) error {
	id := uuid.NewString()
	body, err := json.Marshal(events.Canonical(events.NewContainmentEvent("evt-"+id, eventType, "", sw.TenantSwitchID, sw.TenantID, "",
		a.ActorID, a.CorrelationID, payload)))
	if err != nil {
		return fmt.Errorf("build %s event: %w", eventType, err)
	}
	if err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggregateTenantSwitch, AggregateID: sw.TenantSwitchID, EventType: eventType,
		TenantID: sw.TenantID, ActorID: a.ActorID, CorrelationID: a.CorrelationID,
		Payload: json.RawMessage(body),
	}); err != nil {
		return fmt.Errorf("emit %s: %w", eventType, err)
	}
	return nil
}

// evidence is the evidence reference the switch itself carries ("" when it has none); it is never derived.
func (sw *Switch) evidence() string {
	if sw.EvidenceRef == nil {
		return ""
	}
	return *sw.EvidenceRef
}
