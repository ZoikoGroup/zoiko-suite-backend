package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

// Close gate modes (tracker PC-05b; CTO directive ZS-FIN-CTO-002 D4 option B; migration 000039; SPEC_DEVIATIONS B47).
//
// A request records a mode for (legal entity, book, gate) as PENDING_APPROVAL, numbered as the scope's next version. A
// principal other than the requester approves it, or anyone with approve permission rejects it with a reason. Requests
// and decisions of one scope are serialized by a transaction advisory lock on the scope, and the database refuses a second
// pending request, a version out of sequence, a self-approval and a weakening without a change-control reference.

const closeGateModeColumns = `
	mode_id::text, tenant_id, legal_entity_id, book_id, gate, mode, version, status, reason, provisional_until,
	change_control_ref, requested_by_principal_id, requested_at, decided_by_principal_id, decided_at, decision_reason`

func scanCloseGateMode(row pgx.Row) (*domain.GateModeSetting, error) {
	var m domain.GateModeSetting
	if err := row.Scan(&m.ModeID, &m.TenantID, &m.LegalEntityID, &m.BookID, &m.Gate, &m.Mode, &m.Version, &m.Status, &m.Reason,
		&m.ProvisionalUntil, &m.ChangeControlRef, &m.RequestedByPrincipalID, &m.RequestedAt, &m.DecidedByPrincipalID,
		&m.DecidedAt, &m.DecisionReason); err != nil {
		return nil, err
	}
	return &m, nil
}

func loadCloseGateMode(ctx context.Context, tx pgx.Tx, m *domain.GateModeSetting, id string) error {
	got, err := scanCloseGateMode(tx.QueryRow(ctx, `SELECT `+closeGateModeColumns+` FROM close_gate_modes
		WHERE tenant_id = $1 AND mode_id = $2`, tenantOf(ctx), id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrGateModeNotFound
	}
	if err != nil {
		return err
	}
	*m = *got
	return nil
}

// lockGateScope serializes every request and decision of one scope for the rest of the transaction.
func lockGateScope(ctx context.Context, tx pgx.Tx, legalEntityID, bookID, gate string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('close_gate_mode|' || $1 || '|' || $2 || '|' || $3 || '|' || $4, 0))`,
		tenantOf(ctx), legalEntityID, bookID, gate)
	return err
}

// approvedGateMode is the latest approved mode of a scope, or nil.
func approvedGateMode(ctx context.Context, tx pgx.Tx, legalEntityID, bookID, gate string) (*domain.GateModeSetting, error) {
	m, err := scanCloseGateMode(tx.QueryRow(ctx, `SELECT `+closeGateModeColumns+` FROM close_gate_modes
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND book_id = $3 AND gate = $4 AND status = $5
		ORDER BY version DESC LIMIT 1`, tenantOf(ctx), legalEntityID, bookID, gate, domain.AmendmentStatusApproved))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return m, err
}

// weakens reports whether mode is below the scope's approved mode (no approved mode is ENFORCE).
func weakens(prev *domain.GateModeSetting, mode string) bool {
	prevMode := domain.GateModeEnforce
	if prev != nil {
		prevMode = prev.Mode
	}
	return domain.GateModeStrength(mode) < domain.GateModeStrength(prevMode)
}

func blank(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }

// RequestCloseGateMode records m (LegalEntityID, BookID, Gate, Mode, Reason, ProvisionalUntil, ChangeControlRef,
// RequestedByPrincipalID, RequestedAt) as PENDING_APPROVAL, numbered as the scope's next version, under the caller's
// Idempotency-Key. Refused while another request of the scope is pending, and for a weakening without a change-control
// reference. On return *m holds the recorded request; on a replay, the one the key first recorded.
func (s *PgStore) RequestCloseGateMode(ctx context.Context, m *domain.GateModeSetting, idempotencyKey, requestHash string) (replay bool, err error) {
	load := func(tx pgx.Tx, id string) error { return loadCloseGateMode(ctx, tx, m, id) }
	return s.createWithClaim(ctx, idempotencyKey, CommandRequestCloseGateMode, requestHash, targetCloseGateMode, m.ModeID,
		func(tx pgx.Tx) error {
			if err := lockGateScope(ctx, tx, m.LegalEntityID, m.BookID, m.Gate); err != nil {
				return err
			}
			var pending bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM close_gate_modes WHERE tenant_id = $1 AND legal_entity_id = $2
				AND book_id = $3 AND gate = $4 AND status = $5)`, tenantOf(ctx), m.LegalEntityID, m.BookID, m.Gate,
				domain.AmendmentStatusPendingApproval).Scan(&pending); err != nil {
				return err
			}
			if pending {
				return domain.ErrGateModePending
			}
			prev, err := approvedGateMode(ctx, tx, m.LegalEntityID, m.BookID, m.Gate)
			if err != nil {
				return err
			}
			if weakens(prev, m.Mode) && blank(m.ChangeControlRef) {
				return domain.ErrGateModeNeedsChangeControl
			}
			m.Version = 1
			if prev != nil {
				m.Version = prev.Version + 1
			}
			if _, err := tx.Exec(ctx, `INSERT INTO close_gate_modes (mode_id, tenant_id, legal_entity_id, book_id, gate, mode,
					version, status, reason, provisional_until, change_control_ref, requested_by_principal_id, requested_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF(btrim(COALESCE($11::text, '')), ''), $12, $13)`,
				m.ModeID, tenantOf(ctx), m.LegalEntityID, m.BookID, m.Gate, m.Mode, m.Version, domain.AmendmentStatusPendingApproval,
				m.Reason, m.ProvisionalUntil, m.ChangeControlRef, m.RequestedByPrincipalID, m.RequestedAt); err != nil {
				if isUniqueViolation(err, "idx_close_gate_modes_one_pending") {
					return domain.ErrGateModePending
				}
				return mapPgError(err)
			}
			return load(tx, m.ModeID)
		}, load)
}

// lockPendingGateMode reads the request, locks its scope, and checks it is still pending.
func lockPendingGateMode(ctx context.Context, tx pgx.Tx, modeID string) (*domain.GateModeSetting, error) {
	var cur domain.GateModeSetting
	if err := loadCloseGateMode(ctx, tx, &cur, modeID); err != nil {
		return nil, err
	}
	if err := lockGateScope(ctx, tx, cur.LegalEntityID, cur.BookID, cur.Gate); err != nil {
		return nil, err
	}
	got, err := scanCloseGateMode(tx.QueryRow(ctx, `SELECT `+closeGateModeColumns+` FROM close_gate_modes
		WHERE tenant_id = $1 AND mode_id = $2 FOR UPDATE`, tenantOf(ctx), modeID))
	if err != nil {
		return nil, err
	}
	if got.Status != domain.AmendmentStatusPendingApproval {
		return nil, domain.ErrGateModeNotPending
	}
	return got, nil
}

// ApproveCloseGateMode applies a pending request: in one transaction, under the caller's Idempotency-Key, it becomes the
// scope's approved version (principalID must not be its requester) and close-gate-mode.approved is published. Refused if
// another version was approved since the request. On return *m holds the decided row.
func (s *PgStore) ApproveCloseGateMode(ctx context.Context, modeID, principalID, note string, now time.Time,
	m *domain.GateModeSetting, idempotencyKey, requestHash string) (replay bool, err error) {
	load := func(tx pgx.Tx, id string) error { return loadCloseGateMode(ctx, tx, m, id) }
	return s.transitionWithClaim(ctx, idempotencyKey, CommandApproveCloseGateMode, requestHash, targetCloseGateMode, modeID,
		func(tx pgx.Tx) error {
			cur, err := lockPendingGateMode(ctx, tx, modeID)
			if err != nil {
				return err
			}
			if cur.RequestedByPrincipalID == principalID {
				return domain.ErrSelfApproval
			}
			prev, err := approvedGateMode(ctx, tx, cur.LegalEntityID, cur.BookID, cur.Gate)
			if err != nil {
				return err
			}
			want := 1
			if prev != nil {
				want = prev.Version + 1
			}
			if cur.Version != want {
				return domain.ErrGateModeStale
			}
			if _, err := tx.Exec(ctx, `UPDATE close_gate_modes
				SET status = $3, decided_by_principal_id = $4, decided_at = $5, decision_reason = NULLIF(btrim($6), '')
				WHERE tenant_id = $1 AND mode_id = $2`,
				tenantOf(ctx), modeID, domain.AmendmentStatusApproved, principalID, now, note); err != nil {
				return mapPgError(err)
			}
			if err := load(tx, modeID); err != nil {
				return err
			}
			previous := domain.GateModeEnforce + " (no mode recorded)"
			if prev != nil {
				previous = prev.Mode
			}
			data := map[string]any{
				"mode_id": m.ModeID, "legal_entity_id": m.LegalEntityID, "book_id": m.BookID, "gate": m.Gate,
				"mode": m.Mode, "previous_mode": previous, "version": m.Version, "reason": m.Reason,
				"requested_by_principal_id": m.RequestedByPrincipalID, "approved_by_principal_id": principalID, "approved_at": now,
			}
			if m.ProvisionalUntil != nil {
				data["provisional_until"] = *m.ProvisionalUntil
			}
			if m.ChangeControlRef != nil {
				data["change_control_ref"] = *m.ChangeControlRef
			}
			return s.enqueueFact(ctx, tx, "close-gate-mode", "approved", tenantOf(ctx), m.LegalEntityID, m.ModeID,
				svcmiddleware.CorrelationIDFromContext(ctx), principalID, data)
		}, load)
}

// RejectCloseGateMode marks a pending request REJECTED with reason. Nothing else changes, so no second person is needed
// (a requester may withdraw their own).
func (s *PgStore) RejectCloseGateMode(ctx context.Context, modeID, principalID, reason string, now time.Time,
	m *domain.GateModeSetting, idempotencyKey, requestHash string) (replay bool, err error) {
	load := func(tx pgx.Tx, id string) error { return loadCloseGateMode(ctx, tx, m, id) }
	return s.transitionWithClaim(ctx, idempotencyKey, CommandRejectCloseGateMode, requestHash, targetCloseGateMode, modeID,
		func(tx pgx.Tx) error {
			if _, err := lockPendingGateMode(ctx, tx, modeID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE close_gate_modes
				SET status = $3, decided_by_principal_id = $4, decided_at = $5, decision_reason = $6
				WHERE tenant_id = $1 AND mode_id = $2`,
				tenantOf(ctx), modeID, domain.AmendmentStatusRejected, principalID, now, reason)
			return mapPgError(err)
		}, load)
}

// GetCloseGateMode returns one row.
func (s *PgStore) GetCloseGateMode(ctx context.Context, modeID string) (*domain.GateModeSetting, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var m domain.GateModeSetting
	if err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error { return loadCloseGateMode(ctx, tx, &m, modeID) }); err != nil {
		return nil, err
	}
	return &m, nil
}

// ListCloseGateModes returns every request of a legal entity, oldest first: the version history of its scopes.
func (s *PgStore) ListCloseGateModes(ctx context.Context, legalEntityID string) ([]domain.GateModeSetting, error) {
	return s.queryCloseGateModes(ctx, `SELECT `+closeGateModeColumns+` FROM close_gate_modes
		WHERE tenant_id = $1 AND legal_entity_id = $2 ORDER BY gate, book_id, requested_at, mode_id`, legalEntityID)
}

// ApprovedCloseGateModes returns, for one gate of a legal entity, the latest approved mode of each book ("" is the
// entity-wide scope). domain.EffectiveGateMode resolves them.
func (s *PgStore) ApprovedCloseGateModes(ctx context.Context, legalEntityID, gate string) ([]domain.GateModeSetting, error) {
	return s.queryCloseGateModes(ctx, `SELECT DISTINCT ON (book_id) `+closeGateModeColumns+` FROM close_gate_modes
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND gate = $3 AND status = $4
		ORDER BY book_id, version DESC`, legalEntityID, gate, domain.AmendmentStatusApproved)
}

func (s *PgStore) queryCloseGateModes(ctx context.Context, sql string, args ...any) ([]domain.GateModeSetting, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	out := []domain.GateModeSetting{}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, append([]any{tenantID}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanCloseGateMode(rows)
			if err != nil {
				return err
			}
			out = append(out, *m)
		}
		return rows.Err()
	})
	return out, err
}
