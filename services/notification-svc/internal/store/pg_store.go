package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"zoiko.io/notification-svc/internal/domain"
	"zoiko.io/notification-svc/internal/events"
	svcmiddleware "zoiko.io/notification-svc/internal/middleware"
	"zoiko.io/notification-svc/internal/quota"
)

// mapPgError translates the Postgres failures that are really caller mistakes
// into domain errors, so they stop arriving at the handler as "the store is
// unavailable".
//
// notification_id is a uuid column, so a mistyped id compared against it dies
// inside the driver as SQLSTATE 22P02 before any row is examined, and used to
// reach the caller as 503 store_unavailable — an outage status for a typo in a
// URL. An id that cannot be a UUID names no notification, which is exactly
// what "not found" means. Same fix, same reasoning, as financial-close-svc,
// general-ledger-svc and accounts-payable-svc.
func mapPgError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		return domain.ErrNotificationNotFound
	}
	return err
}

// notificationColumns is the projection every read of the register uses.
//
// It is one constant rather than the same nineteen names written out at each
// call site. The three reads had already drifted before this existed — Get and
// List selected tenant_id and correlation_id, the idempotency replay inside
// Create did not — so a column added for one read reached the others only if
// someone noticed all three. scanNotification below is the matching half:
// the order here and the order there cannot diverge without failing every
// test in the package at once, which is the point.
const notificationColumns = `
	notification_id, tenant_id, legal_entity_id, recipient_principal_id,
	COALESCE(recipient_address, ''), COALESCE(recipient_address_source, ''),
	channel, subject, body, status,
	COALESCE(source_event_type, ''), COALESCE(source_reference, ''),
	correlation_id, COALESCE(failure_reason, ''), COALESCE(provider_response, ''),
	created_by_principal_id, created_at, sent_at, read_at,
	delivery_attempts, next_attempt_at, last_attempt_at,
	unknown_at, resolved_at, COALESCE(resolved_by_principal_id, ''), COALESCE(resolution_note, ''),
	COALESCE(template_id, ''), COALESCE(template_version_id, ''), COALESCE(rendered_content_hash, ''),
	COALESCE(purpose_context, ''), COALESCE(idempotency_key, ''),
	resend_count, COALESCE(last_resend_reason, ''), last_resent_at, COALESCE(last_resent_by_principal_id, ''),
	COALESCE(communication_class, ''), COALESCE(message_intent_id::text, ''), COALESCE(intent_version_id::text, ''),
	job_id::text, not_before, expires_at, COALESCE(cancelled_by, ''), cancelled_at, COALESCE(cancel_reason, ''),
	record_version`

// scannable is satisfied by both pgx.Row and pgx.Rows.
type scannable interface{ Scan(dest ...any) error }

func scanNotification(s scannable, n *domain.Notification) error {
	return s.Scan(
		&n.NotificationID, &n.TenantID, &n.LegalEntityID, &n.RecipientPrincipalID,
		&n.RecipientAddress, &n.RecipientAddressSource,
		&n.Channel, &n.Subject, &n.Body, &n.Status,
		&n.SourceEventType, &n.SourceReference,
		&n.CorrelationID, &n.FailureReason, &n.ProviderResponse,
		&n.CreatedByPrincipalID, &n.CreatedAt, &n.SentAt, &n.ReadAt,
		&n.DeliveryAttempts, &n.NextAttemptAt, &n.LastAttemptAt,
		&n.UnknownAt, &n.ResolvedAt, &n.ResolvedByPrincipalID, &n.ResolutionNote,
		&n.TemplateID, &n.TemplateVersionID, &n.RenderedContentHash,
		&n.PurposeContext, &n.IdempotencyKey,
		&n.ResendCount, &n.LastResendReason, &n.LastResentAt, &n.LastResentByPrincipalID,
		&n.CommunicationClass, &n.MessageIntentID, &n.IntentVersionID,
		&n.JobID, &n.NotBefore, &n.ExpiresAt, &n.CancelledBy, &n.CancelledAt, &n.CancelReason,
		&n.RecordVersion,
	)
}

type PgStore struct {
	pool *pgxpool.Pool

	// quotaLimits is nil unless send quotas are on (WithQuota); nowFn is the clock they use.
	quotaLimits *quota.Limits
	nowFn       func() time.Time

	// eventRegion is the residency region stamped on shared-outbox events (BIZ-03).
	eventRegion string
}

// Option configures a PgStore.
type Option func(*PgStore)

// WithEventRegion sets the residency region carried by every shared-outbox event.
func WithEventRegion(region string) Option {
	return func(s *PgStore) { s.eventRegion = region }
}

func New(pool *pgxpool.Pool, opts ...Option) *PgStore {
	s := &PgStore{pool: pool}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *PgStore) withRLS(ctx context.Context, tenantID string, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("set tenant context: %w", err)
	}

	if err := fn(tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// CreateNotification inserts a new notification in PENDING status, idempotent
// on its dedup key: a retry finds the existing row instead of sending a second
// notification for the same communication.
//
// Two keys, by ruling (migration 000012):
//   - n.IdempotencyKey set (a purpose-scoped send): unique on
//     (tenant_id, idempotency_key). Two communications that share a
//     correlation id but differ in purpose, recipient or channel stay distinct.
//   - n.IdempotencyKey empty (no purpose named): unique on
//     (tenant_id, correlation_id), exactly as before 000012.
//
// Each ON CONFLICT names its own partial unique index, so dedup is decided
// atomically by the database. A check-then-insert would let two concurrent
// requests both pass the check and both send.
func (s *PgStore) CreateNotification(ctx context.Context, n *domain.Notification) (created bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}

	if n.JobID == "" {
		n.JobID = uuid.NewString()
	}
	conflict := `ON CONFLICT (tenant_id, correlation_id) WHERE idempotency_key IS NULL DO NOTHING`
	replay := `SELECT ` + notificationColumns + ` FROM notifications
		WHERE tenant_id = $1 AND correlation_id = $2 AND idempotency_key IS NULL`
	replayKey := n.CorrelationID
	if n.IdempotencyKey != "" {
		conflict = `ON CONFLICT (tenant_id, idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`
		replay = `SELECT ` + notificationColumns + ` FROM notifications
			WHERE tenant_id = $1 AND idempotency_key = $2`
		replayKey = n.IdempotencyKey
	}

	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO notifications (
				notification_id, tenant_id, legal_entity_id, recipient_principal_id,
				recipient_address, recipient_address_source,
				channel, subject, body, status, source_event_type, source_reference,
				correlation_id, created_by_principal_id, created_at,
				template_id, template_version_id, rendered_content_hash,
				purpose_context, idempotency_key, communication_class, intent_version_id,
				job_id, not_before, expires_at, next_attempt_at
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23::uuid,$24,$25,$26)
			`+conflict,
			n.NotificationID, tenantID, n.LegalEntityID, n.RecipientPrincipalID,
			nullIfEmpty(n.RecipientAddress), nullIfEmpty(n.RecipientAddressSource),
			n.Channel, n.Subject, n.Body, n.Status, n.SourceEventType, n.SourceReference,
			n.CorrelationID, n.CreatedByPrincipalID, n.CreatedAt,
			nullIfEmpty(n.TemplateID), nullIfEmpty(n.TemplateVersionID), nullIfEmpty(n.RenderedContentHash),
			nullIfEmpty(n.PurposeContext), nullIfEmpty(n.IdempotencyKey), nullIfEmpty(n.CommunicationClass), nullIfEmpty(n.IntentVersionID),
			n.JobID, n.NotBefore, n.ExpiresAt, n.NextAttemptAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			created = true
			if s.quotaLimits != nil && quota.Counting(ctx) {
				if err := s.consumeQuotaTx(ctx, tx, n); err != nil {
					return err
				}
			}
			prepared, err := events.CommunicationPrepared(n.CorrelationID, *n)
			if err != nil {
				return err
			}
			return enqueue(ctx, tx, tenantID, prepared)
		}

		// Conflict: this communication already exists — fetch it so the caller
		// replays the original send outcome instead of sending a second,
		// divergent one.
		return scanNotification(tx.QueryRow(ctx, replay, tenantID, replayKey), n)
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

func (s *PgStore) GetNotification(ctx context.Context, id string) (*domain.Notification, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var n domain.Notification
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return scanNotification(tx.QueryRow(ctx, `
			SELECT `+notificationColumns+`
			FROM notifications
			WHERE notification_id = $1 AND tenant_id = $2
		`, id, tenantID), &n)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotificationNotFound
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	return &n, nil
}

func (s *PgStore) ListNotifications(ctx context.Context, f domain.ListFilter) ([]domain.Notification, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var out []domain.Notification
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		query := `SELECT ` + notificationColumns + `
			FROM notifications
			WHERE tenant_id = $1`
		args := []any{tenantID}

		if f.LegalEntityID != "" {
			args = append(args, f.LegalEntityID)
			query += fmt.Sprintf(" AND legal_entity_id = $%d", len(args))
		}
		if f.RecipientPrincipalID != "" {
			args = append(args, f.RecipientPrincipalID)
			query += fmt.Sprintf(" AND recipient_principal_id = $%d", len(args))
		}
		if f.Status != "" {
			args = append(args, f.Status)
			query += fmt.Sprintf(" AND status = $%d", len(args))
		}
		if f.UnreadOnly {
			// Read state is an IN_APP concept — see MarkRead. Filtering
			// unread without also constraining the channel would report every
			// email ever sent as "unread", since read_at is NULL for all of
			// them and always will be.
			//
			// FAILED is excluded (17 Dec 2026): an in-app notice refused before it
			// reached the inbox (a recipient's mute) was never delivered, so it
			// cannot be unread. See CountUnread.
			args = append(args, domain.ChannelInApp)
			query += fmt.Sprintf(" AND read_at IS NULL AND channel = $%d AND status <> 'FAILED'", len(args))
		}

		// created_at alone is not a total order — two notifications recorded in
		// the same transaction share a timestamp, and Postgres is free to
		// return them in either order, so a paged read could show one row twice
		// and skip another. notification_id breaks the tie.
		query += " ORDER BY created_at DESC, notification_id DESC"
		args = append(args, f.Limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
		args = append(args, f.Offset)
		query += fmt.Sprintf(" OFFSET $%d", len(args))

		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var n domain.Notification
			if err := scanNotification(rows, &n); err != nil {
				return err
			}
			out = append(out, n)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CompleteDelivery records the final SENT/FAILED status, the delivery
// timestamp and whatever the provider offered as acceptance evidence, and —
// in the same transaction — enqueues notification.sent or notification.failed
// in event_outbox.
//
// The guard on status is what makes the transition one-way: a second attempt,
// or a replay that slipped past the idempotency index, cannot move a concluded
// notification back through SENT. A notification concludes once, and because
// the event is enqueued only when the UPDATE matched, it emits once too.
//
// The event is sealed here, from the row the UPDATE RETURNS, rather than by the
// caller from what it expects the row to be — so delivery_attempts, sent_at and
// the rest on the wire are the committed values, not a prediction of them.
//
// THE TRADE, STATED. Because the enqueue shares the transaction, a failure to
// enqueue fails the conclusion, by which time the provider has already
// accepted the message; the row stays PENDING in flight, the stranded sweep
// eventually reclaims it, and the recipient may get a second copy. That is
// still the right way round: the enqueue can only fail on a deploy fault
// (event_outbox missing, or its CHECK rejecting the type), which affects every
// send equally and should be loud. Committing the conclusion and dropping the
// event is the failure that is silent and indistinguishable from success.
func (s *PgStore) CompleteDelivery(ctx context.Context, id, newStatus, failureReason, providerResponse string, sentAt *time.Time, correlationID string, meta domain.AttemptMeta) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var n domain.Notification
		err := scanNotification(tx.QueryRow(ctx, `
			UPDATE notifications
			SET status            = $1,
			    failure_reason    = $2,
			    provider_response = $3,
			    sent_at           = $4,
			    delivery_attempts = delivery_attempts + 1,
			    submitting_since  = NULL,
			    last_attempt_at   = $4,
			    -- Cleared unconditionally. A concluded notification with a
			    -- retry still scheduled would have the worker re-send a message
			    -- that already went out, which is the duplicate-notice failure
			    -- ZS-SVC-Y-001 §0.4 names directly. The schema refuses that
			    -- combination too; this is what keeps the schema satisfied.
			    next_attempt_at   = NULL
			WHERE notification_id = $5 AND tenant_id = $6 AND status = 'PENDING'
			RETURNING `+notificationColumns,
			newStatus, nullIfEmpty(failureReason), nullIfEmpty(providerResponse), sentAt, id, tenantID), &n)
		if errors.Is(err, pgx.ErrNoRows) {
			// No transition happened, so no event describes one.
			return domain.ErrNotificationNotFound
		}
		if err != nil {
			return err
		}
		outcome := domain.AttemptOutcomeFailed
		if n.Status == domain.StatusSent {
			outcome = domain.AttemptOutcomeAccepted
		}
		attemptedAt := time.Now().UTC()
		if sentAt != nil {
			attemptedAt = *sentAt
		}
		if err := recordAttempt(ctx, tx, n, outcome, providerResponse, failureReason, attemptedAt, meta); err != nil {
			return err
		}
		ev, err := concludedEvent(correlationID, n, failureReason)
		if err != nil {
			return err
		}
		return enqueue(ctx, tx, tenantID, ev)
	})
}

// concludedEvent seals the event for a notification that has just reached
// SENT or FAILED.
func concludedEvent(correlationID string, n domain.Notification, failureReason string) (events.Outbound, error) {
	if n.Status == domain.StatusSent {
		return events.Sent(correlationID, n)
	}
	return events.Failed(correlationID, n, failureReason)
}

// MarkOutcomeUnknown records a delivery attempt whose outcome is
// genuinely ambiguous — see domain.DeliveryOutcome.Unknown's own doc
// comment — and enqueues notification.outcome_unknown in the same
// transaction. Guarded on status = 'PENDING' like CompleteDelivery: a
// notification that concluded (or already went ambiguous) while this
// attempt was in flight must not be overwritten. sentAt is set exactly
// like a concluded attempt — the attempt DID happen, only its outcome is
// unknown — and next_attempt_at is cleared so the ordinary retry worker
// (which only ever claims status = 'PENDING' rows) never touches this
// row again automatically; only ResolveDeliveryOutcome moves it further.
func (s *PgStore) MarkOutcomeUnknown(ctx context.Context, id, tenantID, reason string, attemptedAt time.Time, correlationID string, meta domain.AttemptMeta) error {
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var n domain.Notification
		err := scanNotification(tx.QueryRow(ctx, `
			UPDATE notifications
			SET status            = 'PENDING_UNKNOWN',
			    failure_reason    = $1,
			    sent_at           = $2,
			    unknown_at        = $2,
			    delivery_attempts = delivery_attempts + 1,
			    submitting_since  = NULL,
			    last_attempt_at   = $2,
			    next_attempt_at   = NULL
			WHERE notification_id = $3 AND tenant_id = $4 AND status = 'PENDING'
			RETURNING `+notificationColumns,
			nullIfEmpty(reason), attemptedAt, id, tenantID), &n)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotificationNotFound
		}
		if err != nil {
			return err
		}
		if err := recordAttempt(ctx, tx, n, domain.AttemptOutcomeUnknown, "", reason, attemptedAt, meta); err != nil {
			return err
		}
		ev, err := events.OutcomeUnknown(correlationID, n, reason)
		if err != nil {
			return err
		}
		return enqueue(ctx, tx, tenantID, ev)
	})
	if err != nil {
		return mapPgError(err)
	}
	return nil
}

// ResolveDeliveryOutcome settles a PENDING_UNKNOWN notification to its
// real conclusion — the doc's own "original notification attempt must be
// resolved." Guarded on status = 'PENDING_UNKNOWN': only a genuinely
// ambiguous attempt has something to resolve. sent_at is left exactly as
// it was set when the attempt was made — resolving later clarifies what
// happened, it does not change when the attempt occurred.
//
// Enqueues the event the original attempt would have emitted —
// notification.sent or notification.failed, carrying resolved_at — in the same
// transaction. The spec names no separate "resolved" event.
func (s *PgStore) ResolveDeliveryOutcome(ctx context.Context, p domain.ResolveDeliveryOutcomeParams, resolvedAt time.Time) error {
	if p.TenantID == "" {
		return domain.ErrIdentityMissing
	}
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		var n domain.Notification
		err := scanNotification(tx.QueryRow(ctx, `
			UPDATE notifications
			SET status                   = $1::text,
			    failure_reason           = CASE WHEN $1::text = 'FAILED' THEN $2 ELSE '' END,
			    provider_response        = COALESCE(NULLIF($3, ''), provider_response),
			    resolved_at              = $4,
			    resolved_by_principal_id = $5,
			    resolution_note          = $2
			WHERE notification_id = $6 AND tenant_id = $7 AND status = 'PENDING_UNKNOWN'
			RETURNING `+notificationColumns,
			p.ResolvedStatus, p.ResolutionNote, nullIfEmpty(p.ProviderResponse), resolvedAt,
			p.ActorPrincipalID, p.NotificationID, p.TenantID), &n)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotificationNotFound
		}
		if err != nil {
			return err
		}
		ev, err := concludedEvent(p.CorrelationID, n, p.ResolutionNote)
		if err != nil {
			return err
		}
		return enqueue(ctx, tx, p.TenantID, ev)
	})
	if err != nil {
		return mapPgError(err)
	}
	return nil
}

// ScheduleRetry records a failed attempt that is worth making again.
//
// The notification stays PENDING — it has not concluded — and carries the
// reason for the attempt that just failed, so a notification waiting on its
// fourth try still says what went wrong on the third.
//
// Guarded on status = 'PENDING' like CompleteDelivery: a notification that
// concluded while this attempt was in flight must not be dragged back into the
// retry queue.
func (s *PgStore) ScheduleRetry(ctx context.Context, id, tenantID, failureReason string, attemptedAt, nextAttemptAt time.Time, meta domain.AttemptMeta) error {
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var n domain.Notification
		err := scanNotification(tx.QueryRow(ctx, `
			UPDATE notifications
			SET failure_reason    = $1,
			    delivery_attempts = delivery_attempts + 1,
			    submitting_since  = NULL,
			    last_attempt_at   = $2,
			    next_attempt_at   = $3
			WHERE notification_id = $4 AND tenant_id = $5 AND status = 'PENDING'
			RETURNING `+notificationColumns,
			nullIfEmpty(failureReason), attemptedAt, nextAttemptAt, id, tenantID), &n)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotificationNotFound
		}
		if err != nil {
			return err
		}
		// The failed attempt is recorded even though the notification has not
		// concluded: RETRYING is what that one submission achieved, and the
		// next attempt's record must not overwrite it.
		meta.Retryable = true
		return recordAttempt(ctx, tx, n, domain.AttemptOutcomeRetrying, "", failureReason, attemptedAt, meta)
	})
	if err != nil {
		return mapPgError(err)
	}
	return nil
}

// FindDueRetries lists notifications whose next attempt is due, across every
// tenant.
//
// This is the one read in the service that crosses tenants, and it is built to
// give up as little as possible for that:
//
//   - It runs under app.platform_scope, which migration 000004 honours with a
//     SELECT-ONLY policy. Nothing is written here. The claim is a separate,
//     tenant-scoped statement — see ClaimRetry — so the hatch never has to
//     authorise a write.
//   - It projects notification_id and tenant_id and nothing else. Subjects,
//     bodies and recipient addresses never cross the hatch; the worker
//     re-reads each notification tenant-scoped before doing anything with it.
//   - set_config(..., true) is transaction-local, so the flag cannot survive
//     on a pooled connection into somebody's request.
func (s *PgStore) FindDueRetries(ctx context.Context, now time.Time, limit int) ([]domain.DueRetry, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT set_config('app.platform_scope', 'true', true)"); err != nil {
		return nil, fmt.Errorf("set platform scope: %w", err)
	}

	rows, err := tx.Query(ctx, `
		SELECT notification_id, tenant_id
		FROM notifications
		WHERE status = 'PENDING'
		  AND next_attempt_at IS NOT NULL
		  AND next_attempt_at <= $1
		-- Security first, then transactional, then operational (ZS-SVC-Y-001 6.5, backpressure
		-- preserves priority): when more is due than one batch can send, a password reset is not
		-- stuck behind a pile of reminders. Within a priority, oldest first. Nothing is dropped.
		ORDER BY CASE communication_class WHEN 'S0' THEN 0 WHEN 'A1' THEN 2 ELSE 1 END, next_attempt_at
		LIMIT $2
	`, now, limit)
	if err != nil {
		return nil, err
	}

	var due []domain.DueRetry
	for rows.Next() {
		var d domain.DueRetry
		if err := rows.Scan(&d.NotificationID, &d.TenantID); err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit transaction: %w", err)
	}
	return due, nil
}

// FindStrandedDeliveries lists notifications that are in flight and have been
// for longer than any attempt could plausibly take, across every tenant.
//
// WHAT A STRANDED ROW IS. PENDING with next_attempt_at NULL means "in flight
// right now" (domain.Notification says so, and ClaimRetry creates that state
// deliberately). Nothing ever moves such a row on its own: FindDueRetries
// requires next_attempt_at IS NOT NULL, so a notification left in flight is
// invisible to the retry path forever — never delivered, never failed, never
// re-attempted, and showing in the register as PENDING, which reads as
// progress rather than as a problem.
//
// FOUR WAYS A ROW GETS THERE, all of them real:
//
//  1. The process dies between CreateNotification and the statement that
//     concludes or reschedules the send.
//  2. ScheduleRetry itself fails. The handler answers 503 and returns, leaving
//     the row it just created in flight.
//  3. CompleteDelivery fails, identically.
//  4. The request context is cancelled mid-attempt. Both the delivery call and
//     the store write that records its outcome run on r.Context(), and the
//     server's WriteTimeout is 15s, so a provider that takes longer than the
//     request lives means the outcome cannot be written.
//
// Measured on the dev database on 2026-09-08: five notifications from
// 2026-09-02 in exactly this state, delivery_attempts = 0, six days old, with
// no mechanism in the service that would ever have touched them again.
// internal/retry's own RunOnce comment said a claimed row left "PENDING with
// nothing scheduled ... is what the sweep below is for". There was no sweep.
//
// SAFETY, which is the whole reason for the staleBefore parameter. A row that
// is genuinely being attempted right now looks identical to a stranded one —
// the difference is only how long it has looked that way. Reviving a row
// another replica is mid-SMTP on would send the message twice. staleBefore
// must therefore be older than the longest attempt the service can make: the
// SMTP provider's own timeout defaults to 10s and the HTTP server's
// WriteTimeout is 15s, so an attempt cannot outlive ~30s, and the default
// threshold is 15 minutes — two orders of magnitude of headroom.
//
// COALESCE(last_attempt_at, created_at) is the in-flight-since clock: a row
// stranded before its first attempt has no last_attempt_at at all, which is
// the majority of the case above and would be skipped by a predicate on
// last_attempt_at alone.
//
// Same tenant posture as FindDueRetries, for the same reasons: platform-scope
// SELECT only, transaction-local, and a projection of nothing but the id and
// the tenant, so no subject, body or recipient address crosses the hatch.
func (s *PgStore) FindStrandedDeliveries(ctx context.Context, staleBefore time.Time, limit int) ([]domain.DueRetry, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT set_config('app.platform_scope', 'true', true)"); err != nil {
		return nil, fmt.Errorf("set platform scope: %w", err)
	}

	rows, err := tx.Query(ctx, `
		SELECT notification_id, tenant_id, submitting_since IS NOT NULL
		FROM notifications
		WHERE status = 'PENDING'
		  AND next_attempt_at IS NULL
		  AND COALESCE(submitting_since, last_attempt_at, created_at) <= $1
		ORDER BY COALESCE(submitting_since, last_attempt_at, created_at)
		LIMIT $2
	`, staleBefore, limit)
	if err != nil {
		return nil, err
	}

	var stranded []domain.DueRetry
	for rows.Next() {
		var d domain.DueRetry
		if err := rows.Scan(&d.NotificationID, &d.TenantID, &d.Submitted); err != nil {
			rows.Close()
			return nil, err
		}
		stranded = append(stranded, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit transaction: %w", err)
	}
	return stranded, nil
}

// ReviveStranded puts a stranded notification back on the retry schedule,
// returning whether this caller was the one that did it.
//
// It schedules rather than concludes, deliberately. The service does not know
// whether a stranded attempt reached the provider — that is exactly the
// information the crash destroyed — so the choice is between a notice that may
// arrive twice and one that certainly never arrives. For a governed
// notification the first is the right way to be wrong, and the staleness
// threshold keeps it rare; SENT rows are never touched, so a delivery that DID
// record its success is never re-sent.
//
// Tenant-scoped, like every other write in the retry path: the platform-scope
// hatch is read-only and buys the worker the ability to FIND work, never to
// change it.
//
// The staleness predicate is repeated inside the UPDATE and is the claim. A
// row that stopped being stranded between the find and this statement — a
// replica concluded it, or a fresh attempt updated last_attempt_at — no longer
// matches, so this affects zero rows and says so, rather than dragging a
// live notification back onto the schedule. Same shape as ClaimRetry, where
// the row itself is the claim and no advisory lock is needed.
func (s *PgStore) ReviveStranded(ctx context.Context, id, tenantID string, staleBefore, nextAttemptAt time.Time) (bool, error) {
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}

	var revived bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		res, err := tx.Exec(ctx, `
			UPDATE notifications SET next_attempt_at = $1
			WHERE notification_id = $2
			  AND tenant_id = $3
			  AND status = 'PENDING'
			  AND next_attempt_at IS NULL
			  -- Never a row that was handed to a provider: that one is
			  -- MarkStrandedUnknown's (migration 000013).
			  AND submitting_since IS NULL
			  AND COALESCE(last_attempt_at, created_at) <= $4
		`, nextAttemptAt, id, tenantID, staleBefore)
		if err != nil {
			return err
		}
		revived = res.RowsAffected() == 1
		return nil
	})
	if err != nil {
		return false, mapPgError(err)
	}
	return revived, nil
}

// SetRecipientAddress fills in an address a first attempt could not resolve,
// for a notification that is still PENDING.
//
// Guarded on an empty current value, not just on status: the address on a
// notification is a delivery snapshot, and overwriting one that a previous
// attempt already used would rewrite the record of where a message actually
// went. Only the absent case is fillable.
func (s *PgStore) SetRecipientAddress(ctx context.Context, id, tenantID, address, source string) error {
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		res, err := tx.Exec(ctx, `
			UPDATE notifications
			SET recipient_address = $1, recipient_address_source = $2
			WHERE notification_id = $3
			  AND tenant_id = $4
			  AND status = 'PENDING'
			  AND (recipient_address IS NULL OR recipient_address = '')
		`, address, source, id, tenantID)
		if err != nil {
			return err
		}
		if res.RowsAffected() == 0 {
			return domain.ErrNotificationNotFound
		}
		return nil
	})
	if err != nil {
		return mapPgError(err)
	}
	return nil
}

// ClaimRetry takes ownership of one due notification, returning whether this
// caller got it.
//
// Tenant-scoped, deliberately: the platform-scope hatch is read-only, so every
// write in the retry path runs under the notification's own tenant exactly as
// a request would. The hatch buys the worker the ability to FIND work and
// nothing more.
//
// The claim is the `next_attempt_at IS NOT NULL` predicate. Whoever's UPDATE
// affects a row has taken it; a second replica polling the same second affects
// zero rows and is told so. That is why this needs no SKIP LOCKED and no
// advisory lock — the row itself is the claim, and clearing next_attempt_at
// leaves the notification "in flight" (PENDING, nothing scheduled) until the
// attempt concludes or re-schedules it.
func (s *PgStore) ClaimRetry(ctx context.Context, id, tenantID string) (bool, error) {
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}

	var claimed bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		res, err := tx.Exec(ctx, `
			UPDATE notifications SET next_attempt_at = NULL
			WHERE notification_id = $1
			  AND tenant_id = $2
			  AND status = 'PENDING'
			  AND next_attempt_at IS NOT NULL
		`, id, tenantID)
		if err != nil {
			return err
		}
		claimed = res.RowsAffected() == 1
		return nil
	})
	if err != nil {
		return false, mapPgError(err)
	}
	return claimed, nil
}

// MarkRead records that the recipient has seen an in-app notice.
//
// Two constraints are enforced in the statement rather than left to the
// handler, because both are about what the row is allowed to become:
//
//   - recipient_principal_id must match. Read state is the recipient's own
//     assertion; nobody else's read marks it, including an administrator
//     holding NOTIFICATION_VIEW over the whole legal entity. Someone reading
//     the register is not the recipient reading their notice.
//
//   - COALESCE keeps the FIRST read. Re-opening an inbox re-issues the mark,
//     and without this each one would move read_at forward, so "when did they
//     first see this" — the only question read_at can answer — would decay
//     into "when did they last look".
//
// Returns ErrNotificationNotFound when no row matches, which covers both an
// unknown id and one addressed to somebody else; the handler distinguishes
// those beforehand so the caller gets 404 or 403 rather than one code for two
// different facts.
func (s *PgStore) MarkRead(ctx context.Context, id, recipientPrincipalID string, readAt time.Time) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		res, err := tx.Exec(ctx, `
			UPDATE notifications
			SET read_at = COALESCE(read_at, $1)
			WHERE notification_id = $2
			  AND tenant_id = $3
			  AND recipient_principal_id = $4
			  AND channel = $5
		`, readAt, id, tenantID, recipientPrincipalID, domain.ChannelInApp)
		if err != nil {
			return err
		}
		if res.RowsAffected() == 0 {
			return domain.ErrNotificationNotFound
		}
		return nil
	})
	if err != nil {
		return mapPgError(err)
	}
	return nil
}

// CountUnread returns how many in-app notices the principal has not opened.
//
// Scoped to IN_APP for the same reason MarkRead is: this service cannot know
// whether an email was read. Counting emails here would produce a badge that
// only ever grows, and clearing it would require asserting something untrue.
//
// A FAILED in-app row is not counted either (17 Dec 2026): it is a notice the
// guard refused because the recipient muted in-app for routine messages, so it
// never reached the inbox and lighting the bell for it would undo the mute.
func (s *PgStore) CountUnread(ctx context.Context, recipientPrincipalID string) (int, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return 0, domain.ErrIdentityMissing
	}

	var count int
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM notifications
			WHERE tenant_id = $1
			  AND recipient_principal_id = $2
			  AND channel = $3
			  AND read_at IS NULL
			  AND status <> 'FAILED'
		`, tenantID, recipientPrincipalID, domain.ChannelInApp).Scan(&count)
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// nullIfEmpty writes SQL NULL for an empty optional string.
//
// The columns it guards are nullable and read back through COALESCE, so an
// empty string and NULL are indistinguishable on the way out. They are not
// indistinguishable to a CHECK constraint: notifications_failed_has_reason
// tests
//
//	failure_reason IS NOT NULL AND failure_reason <> ''
//
// and a partial index or a future NOT NULL would treat the empty string as a
// present value. Storing the absence as absence keeps the column honest.
//
// The SQL is in an indented block rather than inline, and that is not
// cosmetic. gofmt normalises doc comments (Go 1.19+) and rewrites a bare pair
// of single quotes into a typographic closing quote — so written inline, this
// comment silently became `failure_reason <> ”`, which is not valid SQL and no
// longer describes the constraint. It is why this file failed gofmt for as long
// as it did: the only way to make it pass was to let gofmt corrupt the one
// sentence explaining the function. An indented block is preserved verbatim.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
