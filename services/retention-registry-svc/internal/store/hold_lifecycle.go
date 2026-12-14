package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/retention-registry-svc/internal/domain"
	"zoiko.io/retention-registry-svc/internal/outbox"
)

// correlationOf takes the correlation id from the first outbox event, which is
// where the handler already put it.
func correlationOf(evts []outbox.Event) string {
	if len(evts) > 0 {
		return evts[0].CorrelationID
	}
	return ""
}

// insertHoldEvent appends to the hold's history inside the caller's transaction.
func insertHoldEvent(ctx context.Context, tx pgx.Tx, h *domain.LegalHold, eventType, actor, correlationID string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("marshal hold event detail: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO hold_events (event_id, legal_hold_id, tenant_id, event_type, actor_principal_id, revision, detail, correlation_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''))`,
		uuid.NewString(), h.LegalHoldID, h.TenantID, eventType, actor, h.Revision, raw, correlationID)
	return err
}

// lockHold reads a hold FOR UPDATE, scoped to the caller's tenant. A hold in another
// tenant, or one that does not exist, is ErrLegalHoldNotFound.
func lockHold(ctx context.Context, tx pgx.Tx, id, callerTenantID string) (*domain.LegalHold, error) {
	if callerTenantID == "" {
		return nil, domain.ErrTenantMissing
	}
	if _, err := uuid.Parse(id); err != nil {
		return nil, domain.ErrLegalHoldNotFound
	}
	h, err := scanHold(tx.QueryRow(ctx, `
		SELECT `+holdColumns+`
		FROM legal_holds
		WHERE legal_hold_id = $1 AND (tenant_id IS NULL OR tenant_id = $2::uuid)
		FOR UPDATE`, id, callerTenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrLegalHoldNotFound
	}
	return h, err
}

func checkRevision(h *domain.LegalHold, expected *int) error {
	if expected != nil && *expected != h.Revision {
		return domain.ErrHoldStaleRevision
	}
	return nil
}

// TransitionLegalHold applies one lifecycle command under a row lock, so the status
// rules and the segregation-of-duties rule hold at the write and not only in the
// handler. The hold's history and the outbox events are written in the same
// transaction.
//
//	SUBMIT           DRAFT             -> APPROVAL_PENDING
//	APPROVE          APPROVAL_PENDING  -> ACTIVE            by someone other than its maker or submitter
//	VOID             DRAFT, APPROVAL_PENDING -> VOIDED       a protecting hold can never be voided
//	REQUEST_RELEASE  ACTIVE            -> RELEASE_PENDING   still protecting
//	REJECT_RELEASE   RELEASE_PENDING   -> ACTIVE
func (s *PgStore) TransitionLegalHold(ctx context.Context, in domain.TransitionInput, correlationID string, outboxEvents ...outbox.Event) (*domain.LegalHold, error) {
	var out *domain.LegalHold
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		h, err := lockHold(ctx, tx, in.ID, in.CallerTenantID)
		if err != nil {
			return err
		}
		if err := checkRevision(h, in.ExpectedRevision); err != nil {
			return err
		}
		now := time.Now().UTC()
		actor := in.Actor
		var eventType string
		detail := map[string]any{"from": h.HoldStatus}

		switch in.Command {
		case domain.CmdSubmit:
			if h.HoldStatus != domain.HoldStatusDraft {
				return domain.ErrHoldWrongState
			}
			h.HoldStatus, eventType = domain.HoldStatusApprovalPending, "SUBMITTED"
			h.SubmittedByPrincipalID, h.SubmittedAt = &actor, &now
		case domain.CmdApprove:
			if h.HoldStatus != domain.HoldStatusApprovalPending {
				return domain.ErrHoldWrongState
			}
			if actor == h.CreatedByPrincipalID || (h.SubmittedByPrincipalID != nil && actor == *h.SubmittedByPrincipalID) {
				return domain.ErrHoldSelfDecision
			}
			h.HoldStatus, eventType = domain.HoldStatusActive, "ACTIVATED"
			h.ApprovedByPrincipalID, h.ApprovedAt, h.ActivatedAt = &actor, &now, &now
			h.StartedAt = now
			if h.NextReviewAt == nil && h.ReviewCadenceDays != nil {
				next := now.AddDate(0, 0, *h.ReviewCadenceDays)
				h.NextReviewAt = &next
			}
		case domain.CmdVoid:
			reason, ok := domain.NormaliseText(in.Reason)
			if !ok {
				return domain.ErrHoldReasonRequired
			}
			if h.HoldStatus != domain.HoldStatusDraft && h.HoldStatus != domain.HoldStatusApprovalPending {
				return domain.ErrHoldWrongState
			}
			h.HoldStatus, eventType = domain.HoldStatusVoided, "VOIDED"
			h.VoidedByPrincipalID, h.VoidedAt, h.VoidReason = &actor, &now, &reason
			detail["reason"] = reason
		case domain.CmdRequestRelease:
			reason, ok := domain.NormaliseText(in.Reason)
			if !ok {
				return domain.ErrHoldReasonRequired
			}
			if h.HoldStatus != domain.HoldStatusActive {
				return domain.ErrHoldWrongState
			}
			h.HoldStatus, eventType = domain.HoldStatusReleasePending, "RELEASE_REQUESTED"
			h.ReleaseRequestedByPrincipalID, h.ReleaseRequestedAt, h.ReleaseReason = &actor, &now, &reason
			detail["reason"] = reason
		case domain.CmdRejectRelease:
			if h.HoldStatus != domain.HoldStatusReleasePending {
				return domain.ErrHoldWrongState
			}
			h.HoldStatus, eventType = domain.HoldStatusActive, "RELEASE_REJECTED"
			if note, ok := domain.NormaliseText(in.Reason); ok {
				detail["reason"] = note
			}
			h.ReleaseRequestedByPrincipalID, h.ReleaseRequestedAt, h.ReleaseReason = nil, nil, nil
		default:
			return domain.ErrHoldWrongState
		}
		h.Revision++
		detail["to"] = h.HoldStatus

		if _, err := tx.Exec(ctx, `
			UPDATE legal_holds SET
				hold_status = $2, revision = $3, started_at = $4,
				submitted_by_principal_id = $5, submitted_at = $6,
				approved_by_principal_id = $7, approved_at = $8, activated_at = $9,
				next_review_at = $10,
				release_requested_by_principal_id = $11, release_requested_at = $12, release_reason = $13,
				voided_by_principal_id = $14, voided_at = $15, void_reason = $16
			WHERE legal_hold_id = $1`,
			h.LegalHoldID, h.HoldStatus, h.Revision, h.StartedAt,
			h.SubmittedByPrincipalID, h.SubmittedAt,
			h.ApprovedByPrincipalID, h.ApprovedAt, h.ActivatedAt,
			h.NextReviewAt,
			h.ReleaseRequestedByPrincipalID, h.ReleaseRequestedAt, h.ReleaseReason,
			h.VoidedByPrincipalID, h.VoidedAt, h.VoidReason); err != nil {
			return err
		}
		if err := insertHoldEvent(ctx, tx, h, eventType, actor, correlationID, detail); err != nil {
			return err
		}
		for _, e := range outboxEvents {
			if err := outbox.Insert(ctx, tx, e); err != nil {
				return fmt.Errorf("insert outbox event: %w", err)
			}
		}
		h.Decorate(now)
		out = h
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrLegalHoldNotFound) || errors.Is(err, domain.ErrTenantMissing) ||
			errors.Is(err, domain.ErrHoldWrongState) || errors.Is(err, domain.ErrHoldSelfDecision) ||
			errors.Is(err, domain.ErrHoldStaleRevision) || errors.Is(err, domain.ErrHoldReasonRequired) {
			return nil, err
		}
		return nil, fmt.Errorf("transition legal hold: %w", err)
	}
	return out, nil
}

// ReviewLegalHold records a review of a protecting hold. It changes the review dates
// and nothing else: protection, status and scope are untouched, so an overdue or
// completed review can never lift a hold.
func (s *PgStore) ReviewLegalHold(ctx context.Context, in domain.ReviewInput, correlationID string, outboxEvents ...outbox.Event) (*domain.LegalHold, error) {
	var out *domain.LegalHold
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		h, err := lockHold(ctx, tx, in.ID, in.CallerTenantID)
		if err != nil {
			return err
		}
		if err := checkRevision(h, in.ExpectedRevision); err != nil {
			return err
		}
		if !domain.BlocksDisposal(h.HoldStatus) {
			return domain.ErrHoldWrongState
		}
		now := time.Now().UTC()
		h.LastReviewedAt = &now
		switch {
		case in.NextReviewAt != nil:
			h.NextReviewAt = in.NextReviewAt
		case h.ReviewCadenceDays != nil:
			next := now.AddDate(0, 0, *h.ReviewCadenceDays)
			h.NextReviewAt = &next
		default:
			h.NextReviewAt = nil
		}
		h.Revision++
		if _, err := tx.Exec(ctx, `
			UPDATE legal_holds SET last_reviewed_at = $2, next_review_at = $3, revision = $4
			WHERE legal_hold_id = $1`, h.LegalHoldID, h.LastReviewedAt, h.NextReviewAt, h.Revision); err != nil {
			return err
		}
		detail := map[string]any{"outcome": in.Outcome, "note": in.Note}
		if h.NextReviewAt != nil {
			detail["next_review_at"] = h.NextReviewAt.Format(time.RFC3339)
		}
		if err := insertHoldEvent(ctx, tx, h, "REVIEWED", in.Actor, correlationID, detail); err != nil {
			return err
		}
		for _, e := range outboxEvents {
			if err := outbox.Insert(ctx, tx, e); err != nil {
				return fmt.Errorf("insert outbox event: %w", err)
			}
		}
		h.Decorate(now)
		out = h
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrLegalHoldNotFound) || errors.Is(err, domain.ErrTenantMissing) ||
			errors.Is(err, domain.ErrHoldWrongState) || errors.Is(err, domain.ErrHoldStaleRevision) {
			return nil, err
		}
		return nil, fmt.Errorf("review legal hold: %w", err)
	}
	return out, nil
}

// ListHoldEvents returns a hold's history, oldest first. The hold is resolved first,
// scoped to the caller's tenant, so another tenant's hold is ErrLegalHoldNotFound.
func (s *PgStore) ListHoldEvents(ctx context.Context, id, callerTenantID string) ([]domain.HoldEvent, error) {
	if _, err := s.FindLegalHoldByID(ctx, id, callerTenantID); err != nil {
		return nil, err
	}
	out := []domain.HoldEvent{}
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT event_id, legal_hold_id, event_type, actor_principal_id, revision, detail, COALESCE(correlation_id, ''), occurred_at
			FROM hold_events WHERE legal_hold_id = $1
			ORDER BY occurred_at ASC, event_id ASC`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.HoldEvent
			var raw []byte
			if err := rows.Scan(&e.EventID, &e.LegalHoldID, &e.EventType, &e.Actor, &e.Revision, &raw, &e.CorrelationID, &e.OccurredAt); err != nil {
				return err
			}
			_ = json.Unmarshal(raw, &e.Detail)
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list hold events: %w", err)
	}
	return out, nil
}

// SummariseHolds counts the holds visible to the caller (their tenant plus
// platform-wide) in one read, so the counters agree with each other and with the
// register at the same instant.
func (s *PgStore) SummariseHolds(ctx context.Context, callerTenantID string, now time.Time) (*domain.HoldSummary, error) {
	if callerTenantID == "" {
		return nil, domain.ErrTenantMissing
	}
	sum := &domain.HoldSummary{AsOf: now.UTC()}
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT
			  count(*) FILTER (WHERE hold_status = 'ACTIVE'),
			  count(*) FILTER (WHERE hold_status = 'RELEASE_PENDING'),
			  count(*) FILTER (WHERE hold_status = 'DRAFT'),
			  count(*) FILTER (WHERE hold_status = 'APPROVAL_PENDING'),
			  count(*) FILTER (WHERE hold_status IN `+domain.BlockingStatusesSQL+` AND next_review_at >= $2 AND next_review_at < $3),
			  count(*) FILTER (WHERE hold_status IN `+domain.BlockingStatusesSQL+` AND next_review_at < $2),
			  count(*) FILTER (WHERE hold_status IN `+domain.BlockingStatusesSQL+` AND next_review_at IS NULL)
			FROM legal_holds
			WHERE tenant_id IS NULL OR tenant_id = $1::uuid`,
			callerTenantID, sum.AsOf, sum.AsOf.Add(domain.ReviewDueWindow),
		).Scan(&sum.Active, &sum.ReleasePending, &sum.Draft, &sum.ApprovalPending,
			&sum.ReviewDueSoon, &sum.ReviewOverdue, &sum.NoReviewScheduled)
	})
	if err != nil {
		return nil, fmt.Errorf("summarise holds: %w", err)
	}
	return sum, nil
}
