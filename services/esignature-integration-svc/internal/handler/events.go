package handler

import (
	"context"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/events"
)

// Events and the outbox.
//
// A handler no longer publishes after the commit and discards the error. It declares the events a write must announce
// (events.WithIntent) and hands that context to the store. A Postgres store writes them to the transactional outbox in
// the SAME transaction as the state change, so the change and the notice that it happened commit or roll back together,
// and the outbox relay delivers them (at-least-once; consumers de-duplicate on event_id).
//
// A store with no outbox (the in-memory stores) leaves the intent untaken, and settle publishes best-effort through the
// Publisher, which is how those stores behave in tests and local runs.

// envEvent is one event about an envelope.
func envEvent(eventType string, env *domain.SignatureEnvelope, tenantID, actor, correlationID string, payload any) events.PublishParams {
	return events.PublishParams{
		EventType: eventType, AggregateID: env.EnvelopeID, TenantID: tenantID,
		LegalEntityID: env.LegalEntityID, ActorID: actor, CorrelationID: correlationID, Payload: payload,
	}
}

// settle publishes the intent's events through pub unless a store already wrote them to its outbox.
func settle(ctx context.Context, pub events.Publisher, in *events.Intent, result any) {
	if in == nil || in.Taken() || pub == nil {
		return
	}
	for _, p := range in.Params(result) {
		_ = pub.Publish(ctx, p)
	}
}

// statusChangeEvents is the events a forward status change announces: the status event, and for SIGNED / DECLINED the
// signature event as well. No change, no events.
func statusChangeEvents(before string, out *domain.SignatureEnvelope, tenantID, actor, correlationID string) []events.PublishParams {
	if before == out.Status {
		return nil
	}
	evs := []events.PublishParams{envEvent("esignature.envelope."+out.Status, out, tenantID, actor, correlationID, out)}
	switch out.Status {
	case domain.EnvelopeSigned:
		evs = append(evs, envEvent(eventSignatureDone, out, tenantID, actor, correlationID, out))
	case domain.EnvelopeDeclined:
		evs = append(evs, envEvent(eventSignatureDeclined, out, tenantID, actor, correlationID, out))
	}
	return evs
}
