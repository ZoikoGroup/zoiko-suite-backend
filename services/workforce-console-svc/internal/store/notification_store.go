package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/workforce-console-svc/internal/domain"
)

// MaxNotificationAttempts is how many times a notice is tried before it is
// recorded as FAILED. The wait between tries grows from 5 seconds to an hour.
const MaxNotificationAttempts = 20

// DeliveryOutcome is what the relay learned from one delivery attempt.
type DeliveryOutcome int

const (
	// Delivered: notification-svc accepted it (or already held it under the same key).
	Delivered DeliveryOutcome = iota
	// RetryLater: a dependency or a grant is missing; it may clear.
	RetryLater
	// GiveUp: the notice can never be delivered as sent; record why and stop.
	GiveUp
)

// enqueueNotificationTx records that a notice is owed, in the caller's
// transaction. It is idempotent on (tenant, key): the second time is a no-op,
// which is what makes a replayed request or a repeated sweep safe.
func enqueueNotificationTx(ctx context.Context, tx pgx.Tx, n domain.Notification) (bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO workforce_notifications (notification_id, tenant_id, legal_entity_id, kind, notification_key,
			recipient_principal_id, subject, body, source_ref, correlation_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (tenant_id, notification_key) DO NOTHING`,
		uuid.NewString(), n.TenantID, n.LegalEntityID, string(n.Kind), n.Key,
		n.RecipientPrincipalID, n.Subject, n.Body, n.SourceRef, n.CorrelationID)
	if err != nil {
		return false, fmt.Errorf("enqueue notification: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// EnqueueNotification records a notice outside any other change (the sweeps).
func (s *PgStore) EnqueueNotification(ctx context.Context, n domain.Notification) (bool, error) {
	var added bool
	err := s.withRLS(ctx, n.TenantID, func(tx pgx.Tx) error {
		var err error
		added, err = enqueueNotificationTx(ctx, tx, n)
		return err
	})
	return added, err
}

// ClaimNotifications delivers due notices through deliver, one transaction per
// batch, and records each outcome. A transient failure backs the notice off;
// a permanent one, or too many tries, records FAILED with a fixed code. It
// returns how many were delivered.
func (s *PgStore) ClaimNotifications(ctx context.Context, limit int,
	deliver func(context.Context, domain.Notification) (DeliveryOutcome, string)) (int, error) {
	delivered := 0
	err := s.withRelay(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT notification_id::text, tenant_id, legal_entity_id, kind, notification_key,
			       recipient_principal_id, subject, body, source_ref, correlation_id, attempts
			FROM workforce_notifications
			WHERE status = 'PENDING' AND next_attempt_at <= now()
			ORDER BY created_at, notification_id
			LIMIT $1
			FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return fmt.Errorf("claim notifications: %w", err)
		}
		var claimed []domain.Notification
		for rows.Next() {
			var n domain.Notification
			var kind string
			if err := rows.Scan(&n.NotificationID, &n.TenantID, &n.LegalEntityID, &kind, &n.Key,
				&n.RecipientPrincipalID, &n.Subject, &n.Body, &n.SourceRef, &n.CorrelationID, &n.Attempts); err != nil {
				rows.Close()
				return fmt.Errorf("scan notification: %w", err)
			}
			n.Kind = domain.NotificationKind(kind)
			claimed = append(claimed, n)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read notifications: %w", err)
		}
		for _, n := range claimed {
			out, code := deliver(ctx, n)
			attempts := n.Attempts + 1
			switch {
			case out == Delivered:
				_, err = tx.Exec(ctx, `UPDATE workforce_notifications SET status='SENT', sent_at=now(),
					attempts=$2, last_error=NULL WHERE notification_id=$1`, n.NotificationID, attempts)
				delivered++
			case out == RetryLater && attempts < MaxNotificationAttempts:
				_, err = tx.Exec(ctx, `UPDATE workforce_notifications SET attempts=$2, last_error=$3,
					next_attempt_at = now() + LEAST(INTERVAL '1 hour', INTERVAL '5 seconds' * power(2, LEAST($2, 10)))
					WHERE notification_id=$1`, n.NotificationID, attempts, code)
			default: // GiveUp, or RetryLater that has run out of tries
				if out == RetryLater {
					code = "RETRIES_EXHAUSTED:" + code
				}
				_, err = tx.Exec(ctx, `UPDATE workforce_notifications SET status='FAILED', attempts=$2,
					last_error=$3 WHERE notification_id=$1`, n.NotificationID, attempts, code)
			}
			if err != nil {
				return fmt.Errorf("record notification outcome: %w", err)
			}
		}
		return nil
	})
	return delivered, err
}

// EscalationCandidates returns undecided-by-HR leave actions for one tenant that
// start within horizonDays calendar days (or already started) and have no
// escalation yet. It is deliberately generous: the exact working-day rule is
// applied by the caller, which knows the calendar.
func (s *PgStore) EscalationCandidates(ctx context.Context, tenantID string, horizonDays, limit int) ([]domain.Action, error) {
	var out []domain.Action
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+actionCols+` FROM workforce_actions a
			WHERE action_type = 'LEAVE' AND action_state NOT IN ('COMPLETED','CANCELLED')
			  AND due_at IS NOT NULL AND employee_id IS NOT NULL
			  AND (due_at AT TIME ZONE timezone)::date <= (now() AT TIME ZONE timezone)::date + $1::int
			  AND NOT EXISTS (SELECT 1 FROM workforce_notifications n
			        WHERE n.tenant_id = a.tenant_id AND n.notification_key = 'leave-escalation:' || a.action_id::text)
			ORDER BY due_at, action_id
			LIMIT $2`, horizonDays, limit)
		if err != nil {
			return fmt.Errorf("escalation candidates: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var a domain.Action
			if err := scanAction(rows, &a); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}
