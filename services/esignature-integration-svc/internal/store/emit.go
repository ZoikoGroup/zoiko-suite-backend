package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/events"
	"zoiko.io/esignature-integration-svc/internal/outbox"
)

// emitIntent writes the events the caller declared (events.WithIntent) into the transactional outbox using tx, the
// transaction that applies the state change. It MUST be called inside that transaction, after the change, so the
// change and its events commit or roll back together. With no intent on ctx it does nothing. result is what the
// intent's decider turns into events.
//
// Each event gets a fresh outbox_event_id, which becomes its stable event id ("evt-"+id) across every delivery retry.
func emitIntent(ctx context.Context, tx pgx.Tx, result any) error {
	in := events.IntentFrom(ctx)
	if in == nil {
		return nil
	}
	for _, p := range in.Params(result) {
		if p.TenantID == "" {
			return fmt.Errorf("emit %s: tenant is required", p.EventType)
		}
		// A10: the version comes from the aggregate this event is about, never from a different one.
		if p.AggregateRowVersion == nil {
			if aid, v := aggregateVersion(ctx, tx, p.TenantID, result); aid != "" && aid == p.AggregateID {
				p.AggregateRowVersion = v
			}
		}
		id := uuid.NewString()
		if _, err := outbox.Insert(ctx, tx, outbox.Event{
			OutboxEventID: id,
			AggregateType: strings.SplitN(p.EventType, ".", 2)[0],
			AggregateID:   p.AggregateID,
			EventType:     p.EventType,
			TenantID:      p.TenantID,
			LegalEntityID: p.LegalEntityID,
			ActorID:       p.ActorID,
			CorrelationID: p.CorrelationID,
			Payload:       events.Canonical(events.NewOutboxEvent(id, p)),
		}); err != nil {
			return fmt.Errorf("emit %s: %w", p.EventType, err)
		}
	}
	in.MarkTaken()
	return nil
}

// ResolveUnknownResult is what ResolveUnknown hands to the event decider.
type ResolveUnknownResult struct {
	Envelope *domain.SignatureEnvelope
	Attempt  *domain.ProviderAttempt
}

// ParticipantOutcomeResult is what ApplyParticipantOutcome hands to the event decider when signer progress moved the
// envelope (Status is SIGNED or DECLINED).
type ParticipantOutcomeResult struct {
	EnvelopeID    string
	LegalEntityID string
	Status        string
}

// aggregateVersion is the id and row_version, after the write, of the envelope aggregate a store result describes. It is
// ("", nil) for any result that is not an envelope (an artifact verification has no row version) and for an envelope
// whose version cannot be read: a version is never guessed (directive A10).
func aggregateVersion(ctx context.Context, tx pgx.Tx, tenantID string, result any) (string, *int64) {
	var id string
	switch r := result.(type) {
	case *domain.SignatureEnvelope:
		if r != nil && r.RowVersion >= 1 {
			return r.EnvelopeID, &r.RowVersion
		}
		return "", nil
	case *ResolveUnknownResult:
		if r != nil && r.Envelope != nil && r.Envelope.RowVersion >= 1 {
			return r.Envelope.EnvelopeID, &r.Envelope.RowVersion
		}
		return "", nil
	case *ParticipantOutcomeResult:
		if r != nil {
			id = r.EnvelopeID
		}
	case *domain.IntegrityResult:
		if r != nil {
			id = r.EnvelopeID
		}
	default:
		return "", nil
	}
	if id == "" {
		return "", nil
	}
	var v int64
	if err := tx.QueryRow(ctx, `SELECT row_version FROM signature_envelopes WHERE envelope_id = $1 AND tenant_id = $2`, id, tenantID).Scan(&v); err != nil || v < 1 {
		return "", nil
	}
	return id, &v
}
