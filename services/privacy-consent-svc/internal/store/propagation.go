package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	"zoiko.io/privacy-consent-svc/internal/domain"
	"zoiko.io/privacy-consent-svc/internal/middleware"
)

const propagationColumns = `target_id, consent_receipt_id, withdrawal_receipt_id, target_system_id, status, requested_at,
	ack_at, observed_effect_at, retry_count, error_reason, requested_by_principal_id, last_reported_by_principal_id`

func scanPropagationTarget(row pgx.Row) (*domain.PropagationTarget, error) {
	t := &domain.PropagationTarget{}
	err := row.Scan(&t.TargetID, &t.ConsentReceiptID, &t.WithdrawalReceiptID, &t.TargetSystemID, &t.Status, &t.RequestedAt,
		&t.AckAt, &t.ObservedEffectAt, &t.RetryCount, &t.ErrorReason, &t.RequestedByPrincipal, &t.LastReportedPrincipal)
	return t, err
}

type withdrawalRef struct {
	ID          string
	At          time.Time
	Correlation string
}

// withdrawalOf returns the withdrawal of a consent receipt, ErrConsentReceiptNotFound when
// the receipt is not visible to the tenant, or ErrNotWithdrawn when it was not withdrawn.
func withdrawalOf(ctx context.Context, tx pgx.Tx, receiptID string) (*withdrawalRef, error) {
	if _, _, _, _, _, err := receiptContext(ctx, tx, receiptID); err != nil {
		return nil, err
	}
	w := &withdrawalRef{}
	err := tx.QueryRow(ctx, `SELECT withdrawal_receipt_id, created_at, propagation_correlation_id
		FROM withdrawal_receipts WHERE consent_receipt_id = $1`, receiptID).Scan(&w.ID, &w.At, &w.Correlation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotWithdrawn
	}
	return w, err
}

func propagationErr(err error, op string, log *zap.Logger) error {
	for _, d := range []error{domain.ErrConsentReceiptNotFound, domain.ErrNotWithdrawn, domain.ErrPropagationTargetExists,
		domain.ErrPropagationTargetNotFound, domain.ErrConfirmationStale, domain.ErrAlreadyAcknowledged} {
		if errors.Is(err, d) {
			return err
		}
	}
	log.Error("pg "+op+" failed", zap.Error(err))
	return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
}

// AddPropagationTarget declares a downstream system a withdrawal must reach.
func (s *PgStore) AddPropagationTarget(ctx context.Context, receiptID, systemID, principalID string) (*domain.PropagationTarget, error) {
	tenant := middleware.TenantFromContext(ctx)
	var out *domain.PropagationTarget
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		w, err := withdrawalOf(ctx, tx, receiptID)
		if err != nil {
			return err
		}
		t, err := scanPropagationTarget(tx.QueryRow(ctx, `
			INSERT INTO withdrawal_propagation_targets (target_id, tenant_id, consent_receipt_id, withdrawal_receipt_id, target_system_id, requested_by_principal_id)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING `+propagationColumns, uuid.NewString(), tenant, receiptID, w.ID, systemID, principalID))
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return domain.ErrPropagationTargetExists
			}
			return err
		}
		out = t
		return nil
	})
	if err != nil {
		return nil, propagationErr(err, "AddPropagationTarget", s.log)
	}
	return out, nil
}

// RecordPropagationConfirmation stores a downstream system's report. An ACK is final and
// is never downgraded; a FAILED report counts a retry and may be followed by an ACK.
func (s *PgStore) RecordPropagationConfirmation(ctx context.Context, receiptID, systemID string, req domain.PropagationConfirmationRequest, principalID string) (*domain.PropagationTarget, error) {
	var out *domain.PropagationTarget
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		w, err := withdrawalOf(ctx, tx, receiptID)
		if err != nil {
			return err
		}
		if req.ConsentReceiptID != receiptID {
			return domain.ErrConfirmationStale
		}
		cur, err := scanPropagationTarget(tx.QueryRow(ctx, `SELECT `+propagationColumns+`
			FROM withdrawal_propagation_targets WHERE withdrawal_receipt_id = $1 AND target_system_id = $2 FOR UPDATE`, w.ID, systemID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrPropagationTargetNotFound
		}
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		switch req.Outcome {
		case domain.ConfirmAck:
			if cur.Status == domain.TargetAcknowledged {
				out = cur // replay: nothing changes
				return nil
			}
			observed := now
			if req.ObservedEffectAt != nil {
				observed = req.ObservedEffectAt.UTC()
			}
			if observed.Before(w.At) {
				return domain.ErrConfirmationStale
			}
			out, err = scanPropagationTarget(tx.QueryRow(ctx, `
				UPDATE withdrawal_propagation_targets SET status = 'ACKNOWLEDGED', ack_at = $3, observed_effect_at = $4,
					error_reason = NULL, last_reported_by_principal_id = $5
				WHERE withdrawal_receipt_id = $1 AND target_system_id = $2 RETURNING `+propagationColumns,
				w.ID, systemID, now, observed, principalID))
		case domain.ConfirmFailed:
			if cur.Status == domain.TargetAcknowledged {
				return domain.ErrAlreadyAcknowledged
			}
			out, err = scanPropagationTarget(tx.QueryRow(ctx, `
				UPDATE withdrawal_propagation_targets SET status = 'FAILED', retry_count = retry_count + 1,
					error_reason = $3, last_reported_by_principal_id = $4
				WHERE withdrawal_receipt_id = $1 AND target_system_id = $2 RETURNING `+propagationColumns,
				w.ID, systemID, req.ErrorReason, principalID))
		default:
			return fmt.Errorf("unsupported outcome %q", req.Outcome)
		}
		return err
	})
	if err != nil {
		return nil, propagationErr(err, "RecordPropagationConfirmation", s.log)
	}
	return out, nil
}

// GetPropagation returns the withdrawal's targets and the state derived from them.
func (s *PgStore) GetPropagation(ctx context.Context, receiptID string) (*domain.PropagationView, error) {
	var view domain.PropagationView
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		w, err := withdrawalOf(ctx, tx, receiptID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+propagationColumns+` FROM withdrawal_propagation_targets
			WHERE withdrawal_receipt_id = $1 ORDER BY requested_at, target_id`, w.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ts []domain.PropagationTarget
		for rows.Next() {
			t, err := scanPropagationTarget(rows)
			if err != nil {
				return err
			}
			ts = append(ts, *t)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		view = domain.BuildPropagationView(receiptID, w.ID, w.Correlation, ts)
		return nil
	})
	if err != nil {
		return nil, propagationErr(err, "GetPropagation", s.log)
	}
	return &view, nil
}
