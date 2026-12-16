package handler

import (
	"context"
	"net/http"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// announce attaches the event a store call must write to the outbox in the same
// transaction as its change. pick turns the object the store returns into the
// event's aggregate id, legal entity and payload, so the event describes exactly
// what was committed. A call that fails writes no event.
func announce[T any](ctx context.Context, r *http.Request, principalID, eventType string,
	pick func(T) (id, entityID string, payload interface{})) context.Context {
	return announceCorr(ctx, r.Header.Get("X-Correlation-ID"), principalID, eventType, pick)
}

// announceCorr is announce with the correlation id the caller already resolved.
func announceCorr[T any](ctx context.Context, corr, principalID, eventType string,
	pick func(T) (id, entityID string, payload interface{})) context.Context {
	return store.WithEvents(ctx, func(v T) []store.EventDraft {
		id, entityID, payload := pick(v)
		return []store.EventDraft{{
			EventType: eventType, AggregateID: id, LegalEntityID: entityID,
			ActorID: principalID, CorrelationID: corr, Payload: payload,
		}}
	})
}

func pickAction(a *domain.CorporateAction) (string, string, interface{}) {
	return a.ActionID, a.LegalEntityID, a
}

func pickAppointment(a *domain.OfficerAppointment) (string, string, interface{}) {
	return a.AppointmentID, a.LegalEntityID, a
}

func pickShareClass(c *domain.ShareClass) (string, string, interface{}) {
	return c.ShareClassID, c.LegalEntityID, c
}

func pickShareTxn(t *domain.ShareTransaction) (string, string, interface{}) {
	return t.TxnID, t.LegalEntityID, t
}

func pickSnapshot(s *domain.OwnershipSnapshot) (string, string, interface{}) {
	return s.SnapshotID, s.LegalEntityID, s
}

func pickBeneficialOwner(b *domain.BeneficialOwner) (string, string, interface{}) {
	return b.UboID, b.LegalEntityID, b
}

func pickRecord(c *domain.CorporateRecord) (string, string, interface{}) {
	return c.RecordID, c.LegalEntityID, c
}

// A filing carries no legal entity of its own; the caller names the entity of the record it files against.
func pickOfficerFiling(entityID string) func(*domain.OfficerFiling) (string, string, interface{}) {
	return func(f *domain.OfficerFiling) (string, string, interface{}) { return f.FilingID, entityID, f }
}

func pickRecordFiling(entityID string) func(*domain.RecordFiling) (string, string, interface{}) {
	return func(f *domain.RecordFiling) (string, string, interface{}) { return f.FilingID, entityID, f }
}
