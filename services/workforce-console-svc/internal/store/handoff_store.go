package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/events"
)

const handoffCols = `handoff_id, tenant_id, legal_entity_id, action_id, action_type, employee_id::text, destination,
	source_event_id::text, action_version, handoff_state, attempts, ack_ref, reason_code, requested_by,
	acknowledged_by, acknowledged_at, privacy_class, row_version, created_at, updated_at`

func scanHandoff(row pgx.Row, h *domain.Handoff) error {
	var typ, dest, state, privacy string
	if err := row.Scan(&h.HandoffID, &h.TenantID, &h.LegalEntityID, &h.ActionID, &typ, &h.EmployeeID, &dest,
		&h.SourceEventID, &h.ActionVersion, &state, &h.Attempts, &h.AckRef, &h.ReasonCode, &h.RequestedBy,
		&h.AcknowledgedBy, &h.AcknowledgedAt, &privacy, &h.RowVersion, &h.CreatedAt, &h.UpdatedAt); err != nil {
		return err
	}
	h.ActionType = domain.ActionType(typ)
	h.Destination = domain.Destination(dest)
	h.State = domain.HandoffState(state)
	h.PrivacyClass = domain.PrivacyClass(privacy)
	return nil
}

const handoffReceiptCols = `seq, receipt_id, tenant_id, handoff_id, kind, from_state, to_state, actor_id, ack_ref,
	reason_code, policy_version, resulting_version, idempotency_key, correlation_id, occurred_at`

func scanHandoffReceipt(row pgx.Row, r *domain.HandoffReceipt) error {
	var kind, to string
	var from *string
	if err := row.Scan(&r.Seq, &r.ReceiptID, &r.TenantID, &r.HandoffID, &kind, &from, &to, &r.ActorID, &r.AckRef,
		&r.ReasonCode, &r.PolicyVersion, &r.ResultingVersion, &r.IdempotencyKey, &r.CorrelationID, &r.OccurredAt); err != nil {
		return err
	}
	r.Kind = domain.HandoffReceiptKind(kind)
	r.ToState = domain.HandoffState(to)
	if from != nil {
		st := domain.HandoffState(*from)
		r.FromState = &st
	}
	return nil
}

// insertHandoffReceiptAndEvent writes the immutable receipt and the outbox row.
// Always called inside the transaction that changed the handoff.
func insertHandoffReceiptAndEvent(ctx context.Context, tx pgx.Tx, h domain.Handoff, kind domain.HandoffReceiptKind,
	from *domain.HandoffState, eventType string, m Meta) (domain.HandoffReceipt, error) {
	r := domain.HandoffReceipt{
		ReceiptID:        uuid.NewString(),
		TenantID:         h.TenantID,
		HandoffID:        h.HandoffID,
		Kind:             kind,
		FromState:        from,
		ToState:          h.State,
		ActorID:          m.Actor,
		AckRef:           h.AckRef,
		ReasonCode:       h.ReasonCode,
		PolicyVersion:    domain.HandoffPolicyVersion,
		ResultingVersion: h.RowVersion,
		IdempotencyKey:   m.IdempotencyKey,
		CorrelationID:    m.CorrelationID,
	}
	var fromStr *string
	if from != nil {
		f := string(*from)
		fromStr = &f
	}
	err := tx.QueryRow(ctx, `
		INSERT INTO workforce_handoff_receipts (receipt_id, tenant_id, handoff_id, kind, from_state, to_state,
			actor_id, ack_ref, reason_code, policy_version, resulting_version, idempotency_key, correlation_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		RETURNING seq, occurred_at`,
		r.ReceiptID, r.TenantID, r.HandoffID, string(kind), fromStr, string(r.ToState), r.ActorID, r.AckRef,
		r.ReasonCode, r.PolicyVersion, r.ResultingVersion, r.IdempotencyKey, r.CorrelationID).Scan(&r.Seq, &r.OccurredAt)
	if err != nil {
		if isUniqueViolation(err, "idx_workforce_handoff_receipts_idem") {
			return r, domain.ErrIdempotencyReuse
		}
		return r, err
	}
	body, err := events.BuildHandoff(eventType, h, r)
	if err != nil {
		return r, fmt.Errorf("build handoff event: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO workforce_console_outbox (tenant_id, object_id, event_type, payload)
		VALUES ($1, $2, $3, $4::jsonb)`, h.TenantID, h.HandoffID, eventType, string(body)); err != nil {
		return r, fmt.Errorf("write outbox: %w", err)
	}
	return r, nil
}

// handoffReplay returns the result of an earlier command that used this
// idempotency key, or nil when the key is new. A key used for a different kind
// of command, or for another handoff, is refused.
func handoffReplay(ctx context.Context, tx pgx.Tx, tenantID, key string, allowed func(domain.HandoffReceipt, domain.Handoff) bool) (*domain.HandoffResult, error) {
	var r domain.HandoffReceipt
	err := scanHandoffReceipt(tx.QueryRow(ctx, `SELECT `+handoffReceiptCols+` FROM workforce_handoff_receipts
		WHERE tenant_id=$1 AND idempotency_key=$2`, tenantID, key), &r)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var h domain.Handoff
	if err := scanHandoff(tx.QueryRow(ctx, `SELECT `+handoffCols+` FROM workforce_handoffs
		WHERE tenant_id=$1 AND handoff_id=$2`, tenantID, r.HandoffID), &h); err != nil {
		return nil, err
	}
	if !allowed(r, h) {
		return nil, domain.ErrIdempotencyReuse
	}
	return &domain.HandoffResult{Handoff: h, Receipt: r, Replayed: true}, nil
}

// CreateHandoff publishes a completed action to a consumer. Idempotent on the
// request's key; a second handoff for the same action and destination is
// refused (retry a rejected one instead).
func (s *PgStore) CreateHandoff(ctx context.Context, req domain.CreateHandoffRequest, m Meta) (*domain.HandoffResult, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	var res *domain.HandoffResult
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		replay, err := handoffReplay(ctx, tx, tenantID, m.IdempotencyKey, func(r domain.HandoffReceipt, h domain.Handoff) bool {
			return r.Kind == domain.HandoffReceiptRequested && h.ActionID == req.ActionID && h.Destination == req.Destination
		})
		if err != nil || replay != nil {
			res = replay
			return err
		}
		var a domain.Action
		if err := scanAction(tx.QueryRow(ctx, `SELECT `+actionCols+` FROM workforce_actions
			WHERE tenant_id=$1 AND action_id=$2 FOR UPDATE`, tenantID, req.ActionID), &a); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNotFound
			}
			return err
		}
		var completion string
		err = tx.QueryRow(ctx, `SELECT receipt_id::text FROM workforce_decision_receipts
			WHERE tenant_id=$1 AND action_id=$2 AND kind='TRANSITION' AND to_state='COMPLETED'
			ORDER BY seq DESC LIMIT 1`, tenantID, req.ActionID).Scan(&completion)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := domain.GuardCreate(a, req, completion); err != nil {
			return err
		}
		h := domain.Handoff{
			HandoffID:     uuid.NewString(),
			TenantID:      tenantID,
			LegalEntityID: a.LegalEntityID,
			ActionID:      a.ActionID,
			ActionType:    a.ActionType,
			EmployeeID:    a.EmployeeID,
			Destination:   req.Destination,
			SourceEventID: completion,
			ActionVersion: a.RowVersion,
			State:         domain.HandoffPending,
			Attempts:      1,
			RequestedBy:   m.Actor,
			PrivacyClass:  a.PrivacyClass,
			RowVersion:    1,
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO workforce_handoffs (handoff_id, tenant_id, legal_entity_id, action_id, action_type, employee_id,
				destination, source_event_id, action_version, handoff_state, attempts, requested_by, privacy_class, row_version)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'PENDING',1,$10,$11,1)`,
			h.HandoffID, tenantID, h.LegalEntityID, h.ActionID, string(h.ActionType), h.EmployeeID,
			string(h.Destination), h.SourceEventID, h.ActionVersion, h.RequestedBy, string(h.PrivacyClass))
		if err != nil {
			if isUniqueViolation(err, "idx_workforce_handoffs_action") {
				return domain.ErrHandoffExists
			}
			return err
		}
		if err := scanHandoff(tx.QueryRow(ctx, `SELECT `+handoffCols+` FROM workforce_handoffs
			WHERE tenant_id=$1 AND handoff_id=$2`, tenantID, h.HandoffID), &h); err != nil {
			return err
		}
		rc, err := insertHandoffReceiptAndEvent(ctx, tx, h, domain.HandoffReceiptRequested, nil, events.TypeHandoffRequested, m)
		if err != nil {
			return err
		}
		res = &domain.HandoffResult{Handoff: h, Receipt: rc}
		return nil
	})
	return res, err
}

func (s *PgStore) GetHandoff(ctx context.Context, id string) (*domain.Handoff, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(id); err != nil {
		return nil, domain.ErrHandoffNotFound
	}
	var h domain.Handoff
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return scanHandoff(tx.QueryRow(ctx, `SELECT `+handoffCols+` FROM workforce_handoffs
			WHERE tenant_id=$1 AND handoff_id=$2`, tenantID, id), &h)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrHandoffNotFound
	}
	if err != nil {
		return nil, err
	}
	return &h, nil
}

// HandoffFilter narrows a list. EntityID is required: the service scopes every
// read to an authorised entity.
type HandoffFilter struct {
	EntityID string
	ActionID string
	State    domain.HandoffState
	Limit    int
}

func (s *PgStore) ListHandoffs(ctx context.Context, f HandoffFilter) ([]domain.Handoff, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	if f.Limit < 1 || f.Limit > 200 {
		f.Limit = 50
	}
	var out []domain.Handoff
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		q := `SELECT ` + handoffCols + ` FROM workforce_handoffs WHERE tenant_id=$1 AND legal_entity_id=$2`
		args := []any{tenantID, f.EntityID}
		if f.ActionID != "" {
			if _, err := uuid.Parse(f.ActionID); err != nil {
				return nil
			}
			args = append(args, f.ActionID)
			q += fmt.Sprintf(" AND action_id=$%d", len(args))
		}
		if f.State != "" {
			args = append(args, string(f.State))
			q += fmt.Sprintf(" AND handoff_state=$%d", len(args))
		}
		args = append(args, f.Limit)
		q += fmt.Sprintf(" ORDER BY created_at DESC, handoff_id LIMIT $%d", len(args))
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h domain.Handoff
			if err := scanHandoff(rows, &h); err != nil {
				return err
			}
			out = append(out, h)
		}
		return rows.Err()
	})
	return out, err
}

func lockHandoff(ctx context.Context, tx pgx.Tx, tenantID, id string, h *domain.Handoff) error {
	err := scanHandoff(tx.QueryRow(ctx, `SELECT `+handoffCols+` FROM workforce_handoffs
		WHERE tenant_id=$1 AND handoff_id=$2 FOR UPDATE`, tenantID, id), h)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrHandoffNotFound
	}
	return err
}

// Acknowledge records the consumer's answer. The handoff moves PENDING to
// ACKNOWLEDGED or REJECTED; the action it came from is not touched.
func (s *PgStore) Acknowledge(ctx context.Context, id string, req domain.AcknowledgeRequest, m Meta) (*domain.HandoffResult, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(id); err != nil {
		return nil, domain.ErrHandoffNotFound
	}
	var res *domain.HandoffResult
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		replay, err := handoffReplay(ctx, tx, tenantID, m.IdempotencyKey, func(r domain.HandoffReceipt, h domain.Handoff) bool {
			want := domain.HandoffReceiptAcknowledged
			if req.Outcome == domain.OutcomeRejected {
				want = domain.HandoffReceiptRejected
			}
			return h.HandoffID == id && r.Kind == want
		})
		if err != nil || replay != nil {
			res = replay
			return err
		}
		var h domain.Handoff
		if err := lockHandoff(ctx, tx, tenantID, id, &h); err != nil {
			return err
		}
		if err := domain.GuardAcknowledge(h, m.Actor, req); err != nil {
			return err
		}
		from := h.State
		var ref, code *string
		if v := strings.TrimSpace(req.AckRef); v != "" {
			ref = &v
		}
		kind, event, next := domain.HandoffReceiptAcknowledged, events.TypeHandoffAcknowledged, domain.HandoffAcknowledged
		if req.Outcome == domain.OutcomeRejected {
			c := strings.TrimSpace(req.ReasonCode)
			code = &c
			kind, event, next = domain.HandoffReceiptRejected, events.TypeHandoffRejected, domain.HandoffRejected
		}
		if err := scanHandoff(tx.QueryRow(ctx, `
			UPDATE workforce_handoffs SET handoff_state=$3, ack_ref=$4, reason_code=$5, acknowledged_by=$6,
				acknowledged_at=now(), row_version=row_version+1, updated_at=now()
			WHERE tenant_id=$1 AND handoff_id=$2 RETURNING `+handoffCols,
			tenantID, id, string(next), ref, code, m.Actor), &h); err != nil {
			return err
		}
		rc, err := insertHandoffReceiptAndEvent(ctx, tx, h, kind, &from, event, m)
		if err != nil {
			return err
		}
		// Tell whoever asked for the handoff that Payroll rejected it. Written in
		// this transaction, so the notice exists exactly when the rejection does.
		if next == domain.HandoffRejected {
			if _, err := enqueueNotificationTx(ctx, tx, domain.HandoffRejectedNotice(h, m.CorrelationID)); err != nil {
				return err
			}
		}
		res = &domain.HandoffResult{Handoff: h, Receipt: rc}
		return nil
	})
	return res, err
}

// RetryHandoff sends a rejected handoff again: back to PENDING with a higher
// attempt, announced as a new "requested" event.
func (s *PgStore) RetryHandoff(ctx context.Context, id string, req domain.RetryRequest, m Meta) (*domain.HandoffResult, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(id); err != nil {
		return nil, domain.ErrHandoffNotFound
	}
	var res *domain.HandoffResult
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		replay, err := handoffReplay(ctx, tx, tenantID, m.IdempotencyKey, func(r domain.HandoffReceipt, h domain.Handoff) bool {
			return h.HandoffID == id && r.Kind == domain.HandoffReceiptRetried
		})
		if err != nil || replay != nil {
			res = replay
			return err
		}
		var h domain.Handoff
		if err := lockHandoff(ctx, tx, tenantID, id, &h); err != nil {
			return err
		}
		if err := domain.GuardRetry(h, req); err != nil {
			return err
		}
		from := h.State
		if err := scanHandoff(tx.QueryRow(ctx, `
			UPDATE workforce_handoffs SET handoff_state='PENDING', attempts=attempts+1, ack_ref=NULL, reason_code=NULL,
				acknowledged_by=NULL, acknowledged_at=NULL, row_version=row_version+1, updated_at=now()
			WHERE tenant_id=$1 AND handoff_id=$2 RETURNING `+handoffCols, tenantID, id), &h); err != nil {
			return err
		}
		rc, err := insertHandoffReceiptAndEvent(ctx, tx, h, domain.HandoffReceiptRetried, &from, events.TypeHandoffRequested, m)
		if err != nil {
			return err
		}
		res = &domain.HandoffResult{Handoff: h, Receipt: rc}
		return nil
	})
	return res, err
}

// ListHandoffReceipts returns the append-only trail of a handoff after a sequence number.
func (s *PgStore) ListHandoffReceipts(ctx context.Context, handoffID string, afterSeq int64, limit int) ([]domain.HandoffReceipt, int64, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, 0, err
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}
	var out []domain.HandoffReceipt
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+handoffReceiptCols+` FROM workforce_handoff_receipts
			WHERE tenant_id=$1 AND handoff_id=$2 AND seq > $3 ORDER BY seq LIMIT $4`, tenantID, handoffID, afterSeq, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r domain.HandoffReceipt
			if err := scanHandoffReceipt(rows, &r); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, 0, err
	}
	var next int64
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].Seq
	}
	return out, next, nil
}
