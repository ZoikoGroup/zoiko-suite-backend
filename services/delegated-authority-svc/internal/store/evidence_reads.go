package store

// Evidence reads (29 Dec 2026): the three facts this service already recorded
// but never let anybody read.
//
//   - delegation_history: every transition of every grant (append-only, 000010).
//     The register showed only the latest of each step on the grant row, so a
//     resume, an extension or a second suspension left no readable trace.
//   - refused_escalations: every refused attempt to grant or widen authority
//     (000007/000011). Doc 04 §6.3: "denials are as important as grants from an
//     evidential standpoint" — and the table had a writer and no reader.
//   - the register in figures, counted in the database, so a console no longer
//     pages the whole register to count it.
//
// All three run in the tenant's RLS transaction like every other read here.

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/delegated-authority-svc/internal/domain"
	svcmiddleware "zoiko.io/delegated-authority-svc/internal/middleware"
)

// ListHistory answers one grant's history (oldest first) or a register's
// event log (newest first, keyset on history_id).
func (s *PgStore) ListHistory(ctx context.Context, f domain.HistoryFilter) ([]domain.HistoryEntry, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrTenantMissing
	}
	var out []domain.HistoryEntry
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		q := `SELECT h.history_id, h.delegation_id::text, h.version, h.transition, h.status, h.effective_from, h.effective_to,
		             h.actor_principal_id, h.reason, h.recorded_at,
		             g.legal_entity_id, g.delegator_principal_id, g.delegate_principal_id, g.action_type
		        FROM delegation_history h
		        JOIN delegation_grants g ON g.tenant_id = h.tenant_id AND g.delegation_id = h.delegation_id
		       WHERE h.tenant_id = $1`
		args := []any{tenantID}
		if f.DelegationID != "" {
			args = append(args, f.DelegationID)
			q += fmt.Sprintf(" AND h.delegation_id::text = $%d", len(args))
		}
		if f.LegalEntityID != "" {
			args = append(args, f.LegalEntityID)
			q += fmt.Sprintf(" AND g.legal_entity_id = $%d", len(args))
		}
		if f.SelfPrincipalID != "" {
			args = append(args, f.SelfPrincipalID)
			q += fmt.Sprintf(" AND (g.delegator_principal_id = $%d OR g.delegate_principal_id = $%d)", len(args), len(args))
		}
		if f.Transition != "" {
			args = append(args, f.Transition)
			q += fmt.Sprintf(" AND h.transition = $%d", len(args))
		}
		if f.DelegationID != "" {
			q += " ORDER BY h.version, h.history_id"
		} else {
			if f.AfterHistoryID > 0 {
				args = append(args, f.AfterHistoryID)
				q += fmt.Sprintf(" AND h.history_id < $%d", len(args))
			}
			q += " ORDER BY h.history_id DESC"
		}
		if f.Limit > 0 {
			args = append(args, f.Limit)
			q += fmt.Sprintf(" LIMIT $%d", len(args))
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.HistoryEntry
			var status string
			if err := rows.Scan(&e.HistoryID, &e.DelegationID, &e.Version, &e.Transition, &status, &e.EffectiveFrom, &e.EffectiveTo,
				&e.ActorPrincipalID, &e.Reason, &e.RecordedAt,
				&e.LegalEntityID, &e.DelegatorPrincipalID, &e.DelegatePrincipalID, &e.ActionType); err != nil {
				return err
			}
			e.Status = domain.DelegationStatus(status)
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// ListRefusals answers the refused attempts in scope, newest first, keyset on
// (refused_at, refused_id).
func (s *PgStore) ListRefusals(ctx context.Context, f domain.RefusedEscalationFilter) ([]domain.RefusedEscalation, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrTenantMissing
	}
	var out []domain.RefusedEscalation
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		q := `SELECT refused_id::text, tenant_id, legal_entity_id, caller_principal_id, delegator_principal_id, delegate_principal_id,
		             action_type, effective_from, effective_to, refusal_reason,
		             COALESCE(correlation_id, ''), COALESCE(idempotency_key, ''), COALESCE(request_id, ''), COALESCE(source_channel, ''),
		             refused_at
		        FROM refused_escalations WHERE tenant_id = $1`
		args := []any{tenantID}
		add := func(col, v string) {
			if v != "" {
				args = append(args, v)
				q += fmt.Sprintf(" AND %s = $%d", col, len(args))
			}
		}
		add("legal_entity_id", f.LegalEntityID)
		add("caller_principal_id", f.CallerPrincipalID)
		add("delegator_principal_id", f.DelegatorPrincipalID)
		add("delegate_principal_id", f.DelegatePrincipalID)
		add("refusal_reason", f.RefusalReason)
		if f.SelfPrincipalID != "" {
			args = append(args, f.SelfPrincipalID)
			q += fmt.Sprintf(" AND (caller_principal_id = $%d OR delegator_principal_id = $%d)", len(args), len(args))
		}
		if f.AfterRefusedAt != nil {
			args = append(args, *f.AfterRefusedAt, f.AfterID)
			q += fmt.Sprintf(" AND (refused_at, refused_id) < ($%d, $%d::uuid)", len(args)-1, len(args))
		}
		q += " ORDER BY refused_at DESC, refused_id DESC"
		if f.Limit > 0 {
			args = append(args, f.Limit)
			q += fmt.Sprintf(" LIMIT $%d", len(args))
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r domain.RefusedEscalation
			if err := rows.Scan(&r.RefusedID, &r.TenantID, &r.LegalEntityID, &r.CallerPrincipalID, &r.DelegatorPrincipalID,
				&r.DelegatePrincipalID, &r.ActionType, &r.EffectiveFrom, &r.EffectiveTo, &r.RefusalReason,
				&r.CorrelationID, &r.IdempotencyKey, &r.RequestID, &r.SourceChannel, &r.RefusedAt); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// Summary counts the register in scope. Window-aware: a grant still stored
// ACTIVE whose window has ended (the seconds before the sweep) is not in force.
func (s *PgStore) Summary(ctx context.Context, f domain.SummaryFilter) (*domain.DelegationSummary, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrTenantMissing
	}
	horizon := f.ExpiringWithin
	if horizon <= 0 {
		horizon = 7 * 24 * time.Hour
	}
	now := time.Now().UTC()
	sum := &domain.DelegationSummary{Scope: "self", LegalEntityID: f.LegalEntityID, AsAt: now,
		ByStatus: map[string]int64{}, ExpiringWithinDays: int(horizon / (24 * time.Hour)), ByAction: []domain.ActionCount{}}
	if f.LegalEntityID != "" {
		sum.Scope = "entity"
	}
	for _, st := range []domain.DelegationStatus{domain.DelegationStatusProposed, domain.DelegationStatusActive,
		domain.DelegationStatusSuspended, domain.DelegationStatusRevoked, domain.DelegationStatusExpired} {
		sum.ByStatus[string(st)] = 0
	}

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		where := " WHERE tenant_id = $1"
		args := []any{tenantID}
		if f.LegalEntityID != "" {
			args = append(args, f.LegalEntityID)
			where += fmt.Sprintf(" AND legal_entity_id = $%d", len(args))
		}
		if f.SelfPrincipalID != "" {
			args = append(args, f.SelfPrincipalID)
			where += fmt.Sprintf(" AND (delegator_principal_id = $%d OR delegate_principal_id = $%d)", len(args), len(args))
		}
		base := len(args)
		args = append(args, now, now.Add(horizon))
		nowP, horizonP := fmt.Sprintf("$%d", base+1), fmt.Sprintf("$%d", base+2)
		inForce := "status = 'ACTIVE' AND effective_from <= " + nowP + " AND " + nowP + " < effective_to"
		live := "status IN ('PROPOSED', 'ACTIVE', 'SUSPENDED') AND effective_to > " + nowP

		if err := tx.QueryRow(ctx, `SELECT count(*),
				count(*) FILTER (WHERE `+inForce+`),
				count(*) FILTER (WHERE status = 'ACTIVE' AND effective_from > `+nowP+` AND effective_to > `+nowP+`),
				count(*) FILTER (WHERE `+inForce+` AND effective_to <= `+horizonP+`),
				count(*) FILTER (WHERE status = 'PROPOSED' AND effective_to > `+nowP+`),
				count(*) FILTER (WHERE `+live+` AND created_by_principal_id <> delegator_principal_id),
				count(*) FILTER (WHERE `+live+` AND (authority_limit_cents IS NOT NULL OR authority_limit_quantity IS NOT NULL))
			FROM delegation_grants`+where, args...).Scan(&sum.Total, &sum.InForce, &sum.Scheduled, &sum.ExpiringSoon,
			&sum.AwaitingApproval, &sum.OnBehalfLive, &sum.CappedLive); err != nil {
			return err
		}

		rows, err := tx.Query(ctx, `SELECT status, count(*) FROM delegation_grants`+where+` GROUP BY status`, args[:base]...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var st string
			var n int64
			if err := rows.Scan(&st, &n); err != nil {
				rows.Close()
				return err
			}
			sum.ByStatus[st] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		rows, err = tx.Query(ctx, `SELECT action_type, count(*) FILTER (WHERE `+inForce+`), count(*)
			FROM delegation_grants`+where+` AND `+live+` GROUP BY action_type ORDER BY 2 DESC, 3 DESC, action_type`, args[:base+1]...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var a domain.ActionCount
			if err := rows.Scan(&a.ActionType, &a.InForce, &a.Live); err != nil {
				rows.Close()
				return err
			}
			sum.ByAction = append(sum.ByAction, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		rq := `SELECT count(*) FROM refused_escalations WHERE tenant_id = $1 AND refused_at > $2`
		rargs := []any{tenantID, now.Add(-30 * 24 * time.Hour)}
		if f.LegalEntityID != "" {
			rargs = append(rargs, f.LegalEntityID)
			rq += fmt.Sprintf(" AND legal_entity_id = $%d", len(rargs))
		}
		if f.SelfPrincipalID != "" {
			rargs = append(rargs, f.SelfPrincipalID)
			rq += fmt.Sprintf(" AND (caller_principal_id = $%d OR delegator_principal_id = $%d)", len(rargs), len(rargs))
		}
		return tx.QueryRow(ctx, rq, rargs...).Scan(&sum.Refusals30d)
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return sum, nil
}
