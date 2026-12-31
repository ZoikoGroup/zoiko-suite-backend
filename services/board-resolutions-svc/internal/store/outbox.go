package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/events"
	"zoiko.io/board-resolutions-svc/internal/outbox"
)

// commit is the commit point of every write that announces an event. The events the handler staged on ctx are
// INSERTed into outbox_events through the same transaction, then the transaction commits: the change and its notice
// commit or roll back together. result is the aggregate the store is about to return; staged payload functions read it.
func (s *PgStore) commit(ctx context.Context, tx pgx.Tx, result any) error {
	if err := writeStaged(ctx, tx, result); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// writeStaged inserts the staged events (if any) using tx. Exported to tests via the package; the outbox id is the
// event id ("evt-"+id), so a redelivered row keeps its event_id and a consumer can drop the repeat.
func writeStaged(ctx context.Context, tx pgx.Tx, result any) error {
	u := events.UnitFrom(ctx)
	if u == nil {
		return nil
	}
	for _, st := range u.Pending() {
		payload, emit := st.Resolve(result)
		if !emit {
			u.MarkDone(st)
			continue
		}
		id := uuid.NewString()
		p := st.Params
		p.Payload = payload
		if p.EntityID == "" {
			p.EntityID = domain.AggregateID(result)
		}
		if p.LegalEntityID == "" {
			p.LegalEntityID = domain.AggregateLegalEntityID(result)
		}
		if p.EntityID == "" {
			return fmt.Errorf("outbox event %s has no aggregate id", p.EventType)
		}
		// A10: the version and effective date come from the aggregate this event is about, never from a different one.
		if domain.AggregateID(result) == p.EntityID {
			if p.AggregateRowVersion == nil {
				p.AggregateRowVersion = domain.AggregateRowVersion(result)
			}
			if p.EffectiveAt == nil && events.IsCertifying(p.EventType) {
				p.EffectiveAt = domain.AggregateEffectiveAt(result)
			}
		}
		body, err := json.Marshal(events.Canonical(events.NewEvent("evt-"+id, p)))
		if err != nil {
			return fmt.Errorf("build outbox event %s: %w", p.EventType, err)
		}
		if _, err := outbox.Insert(ctx, tx, outbox.Event{
			OutboxEventID: id, AggregateType: events.AggregateType(p.EventType), AggregateID: p.EntityID, EventType: p.EventType,
			TenantID: p.TenantID, LegalEntityID: p.LegalEntityID, ActorID: p.ActorID, CorrelationID: p.CorrelationID,
			Payload: json.RawMessage(body),
		}); err != nil {
			return err
		}
		u.MarkDone(st)
	}
	return nil
}
