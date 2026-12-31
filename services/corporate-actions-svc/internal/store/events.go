package store

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/outbox"
)

// EventDraft is one event a caller wants announced when its change commits. The
// envelope-level fields are the caller's; the store stamps the tenant, the stable
// event id and the timestamp, and writes the row to the outbox in the SAME
// transaction as the change, so the change and the notice commit or roll back
// together. AggregateType is informational (it is not part of the envelope).
type EventDraft struct {
	EventType     string
	AggregateType string
	AggregateID   string
	LegalEntityID string
	ActorID       string
	CorrelationID string
	Payload       interface{}
	// DedupeKey, when set, makes the write idempotent per (tenant, event type, key).
	DedupeKey string
	// AggregateRowVersion is the aggregate's row_version after the write (A10). flushEvents fills it from the store result when
	// the result is the aggregate this event is about; nil when unknown.
	AggregateRowVersion *int64
	// CausationID is what caused the event; empty means the command correlation id.
	CausationID string
}

type eventKey struct{}

// eventSource yields the drafts for one store call. result is whatever the
// store method is about to return (the committed object); a source built for a
// different result type yields nothing.
type eventSource func(result interface{}) []EventDraft

// WithEvents attaches the events one store call must announce. build receives
// the object the store method returns (typed, so a handler cannot mistake it
// for another), and is called inside the transaction just before it commits. A
// store call that fails never reaches it, and a rolled-back change leaves no
// event.
func WithEvents[T any](ctx context.Context, build func(T) []EventDraft) context.Context {
	return addSource(ctx, func(result interface{}) []EventDraft {
		v, ok := result.(T)
		if !ok {
			return nil
		}
		return build(v)
	})
}

// WithDrafts attaches events whose content is already known before the store
// call (the officer term sweep builds its notice from the appointment it loaded).
func WithDrafts(ctx context.Context, drafts ...EventDraft) context.Context {
	return addSource(ctx, func(interface{}) []EventDraft { return drafts })
}

func addSource(ctx context.Context, src eventSource) context.Context {
	prev, _ := ctx.Value(eventKey{}).([]eventSource)
	next := make([]eventSource, 0, len(prev)+1)
	next = append(next, prev...)
	next = append(next, src)
	return context.WithValue(ctx, eventKey{}, next)
}

// flushEvents writes the attached events to the outbox inside tx. Every mutating
// store method calls it immediately before tx.Commit, with the object it returns.
func (s *PgStore) flushEvents(ctx context.Context, tx pgx.Tx, result interface{}) error {
	for _, d := range Drafts(ctx, result) {
		if d.AggregateRowVersion == nil {
			d.AggregateRowVersion = rowVersionOf(result, d.AggregateID)
		}
		if err := insertDraft(ctx, tx, d); err != nil {
			return err
		}
	}
	return nil
}

// Drafts returns the events attached to ctx that a store call returning result must write. It is what flushEvents
// writes, exported so a test double standing in for the store can assert what a caller asked to announce.
func Drafts(ctx context.Context, result interface{}) []EventDraft {
	sources, _ := ctx.Value(eventKey{}).([]eventSource)
	var out []EventDraft
	for _, src := range sources {
		out = append(out, src(result)...)
	}
	return out
}

func insertDraft(ctx context.Context, tx pgx.Tx, d EventDraft) error {
	tenantID := middleware.GetTenantID(ctx)
	id := uuid.NewString()
	aggType := d.AggregateType
	if aggType == "" {
		aggType = "corporate_actions"
	}
	ev := events.NewEvent("evt-"+id, events.PublishParams{
		EventType: d.EventType, ActionID: d.AggregateID, TenantID: tenantID,
		LegalEntityID: d.LegalEntityID, ActorID: d.ActorID, CorrelationID: d.CorrelationID, Payload: d.Payload,
		// A10: only an event of a legal entity takes part; none is invented for one that has no entity.
		LegalContext: d.LegalEntityID != "", CausationID: d.CausationID, AggregateRowVersion: d.AggregateRowVersion,
	})
	_, err := outbox.Insert(ctx, tx, outbox.Event{
		OutboxEventID: id, AggregateType: aggType, AggregateID: d.AggregateID, EventType: d.EventType,
		TenantID: tenantID, LegalEntityID: d.LegalEntityID, ActorID: d.ActorID, CorrelationID: d.CorrelationID,
		DedupeKey: d.DedupeKey, Payload: events.Canonical(ev),
	})
	return err
}

// rowVersionOf is the row_version of the aggregate a store call returned, only when that aggregate is the one the event
// is about (same id) and the version is a real one (>= 1). It is never guessed: nil for any other result.
func rowVersionOf(result interface{}, aggregateID string) *int64 {
	var id string
	var v int64
	switch x := result.(type) {
	case *domain.CorporateAction:
		id, v = x.ActionID, x.RowVersion
	case *domain.ShareTransaction:
		id, v = x.TxnID, x.RowVersion
	case *domain.CorporateRecord:
		id, v = x.RecordID, x.RowVersion
	case *domain.OfficerAppointment:
		id, v = x.AppointmentID, x.RowVersion
	case *domain.BeneficialOwner:
		id, v = x.UboID, x.RowVersion
	case *domain.CapTableCertification:
		id, v = x.CertificationID, x.RowVersion
	default:
		return nil
	}
	if id == "" || id != aggregateID || v < 1 {
		return nil
	}
	return &v
}
