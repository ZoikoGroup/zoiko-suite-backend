package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

// ACC-14 period reperform grants for BNK-05 BR-17h (CTO directive D3; owner sign-off pending). See migration 000027.

const grantColumns = `grant_id, tenant_id, legal_entity_id, fiscal_period_id, action, bank_account_id, run_id, period_revision,
	reason, issued_by, issued_at, expires_at, status, consumed_by, consumed_at, consume_request_id, revoked_by, revoked_at, revoke_reason`

func scanGrant(row interface{ Scan(...any) error }, g *domain.ReperformGrant) error {
	return row.Scan(&g.GrantID, &g.TenantID, &g.LegalEntityID, &g.FiscalPeriodID, &g.Action, &g.BankAccountID, &g.RunID,
		&g.PeriodRevision, &g.Reason, &g.IssuedBy, &g.IssuedAt, &g.ExpiresAt, &g.Status, &g.ConsumedBy, &g.ConsumedAt,
		&g.ConsumeRequestID, &g.RevokedBy, &g.RevokedAt, &g.RevokeReason)
}

// lockPeriodForGrant locks the period row and returns its state and revision. Both the issue and the consume take this
// lock first, so a state transition (which locks the same row) and a grant operation serialise.
func lockPeriodForGrant(ctx context.Context, tx pgx.Tx, tenantID, legalEntityID, periodID string) (*domain.FiscalPeriod, int64, error) {
	var fp domain.FiscalPeriod
	err := tx.QueryRow(ctx, `SELECT fiscal_period_id, legal_entity_id, close_status, reopen_expires_at FROM fiscal_periods
		WHERE fiscal_period_id = $1 AND tenant_id = $2 FOR UPDATE`, periodID, tenantID).Scan(
		&fp.FiscalPeriodID, &fp.LegalEntityID, &fp.CloseStatus, &fp.ReopenExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, domain.ErrFiscalPeriodNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	if legalEntityID != "" && fp.LegalEntityID != legalEntityID {
		return nil, 0, domain.ErrFiscalPeriodNotFound
	}
	var rev int64
	if err := tx.QueryRow(ctx, `SELECT period_revision_of($1, $2)`, tenantID, periodID).Scan(&rev); err != nil {
		return nil, 0, err
	}
	return &fp, rev, nil
}

// IssueReperformGrant issues a grant for one run in a period that accepts ordinary activity now. An earlier grant for
// the same run that expired unused is retired first, so an expired grant never blocks a fresh one.
func (s *PgStore) IssueReperformGrant(ctx context.Context, periodID string, req domain.IssueReperformGrantRequest, issuedBy, correlationID string, ttl time.Duration) (*domain.ReperformGrant, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	if ttl <= 0 || ttl > domain.MaxReperformGrantTTL {
		return nil, domain.ErrGrantTTLInvalid
	}
	var g domain.ReperformGrant
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		fp, rev, err := lockPeriodForGrant(ctx, tx, tenantID, "", periodID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if !fp.OrdinaryPostingAllowed(now) {
			return domain.ErrGrantNotIssuable
		}
		if _, err := tx.Exec(ctx, `UPDATE period_reperform_grants SET status = 'REVOKED', revoked_by = 'system',
			revoked_at = now(), revoke_reason = 'expired unused'
			WHERE tenant_id = $1 AND run_id = $2 AND status = 'ISSUED' AND expires_at <= now()`, tenantID, req.RunID); err != nil {
			return err
		}
		err = scanGrant(tx.QueryRow(ctx, `
			INSERT INTO period_reperform_grants (tenant_id, legal_entity_id, fiscal_period_id, bank_account_id, run_id,
				period_revision, reason, issued_by, expires_at, correlation_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now() + $9::interval, $10)
			RETURNING `+grantColumns,
			tenantID, fp.LegalEntityID, periodID, req.BankAccountID, req.RunID, rev, strings.TrimSpace(req.Reason),
			issuedBy, intervalSeconds(ttl), correlationID), &g)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return domain.ErrGrantAlreadyIssued
		}
		if err != nil {
			return err
		}
		return s.enqueuePeriodEvent(ctx, tx, "reperform-grant-issued", "period.reperform_grant_issued", tenantID,
			g.LegalEntityID, periodID, issuedBy, correlationID, grantEvent(&g))
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return &g, nil
}

// GetReperformGrant returns one grant.
func (s *PgStore) GetReperformGrant(ctx context.Context, grantID string) (*domain.ReperformGrant, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var g domain.ReperformGrant
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		err := scanGrant(tx.QueryRow(ctx, `SELECT `+grantColumns+` FROM period_reperform_grants
			WHERE grant_id::text = $1 AND tenant_id = $2`, grantID, tenantID), &g)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrGrantNotFound
		}
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return &g, nil
}

// RevokeReperformGrant withdraws a grant that has not been consumed.
func (s *PgStore) RevokeReperformGrant(ctx context.Context, grantID, revokedBy, reason, correlationID string) (*domain.ReperformGrant, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var g domain.ReperformGrant
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		err := scanGrant(tx.QueryRow(ctx, `SELECT `+grantColumns+` FROM period_reperform_grants
			WHERE grant_id::text = $1 AND tenant_id = $2 FOR UPDATE`, grantID, tenantID), &g)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrGrantNotFound
		}
		if err != nil {
			return err
		}
		switch g.Status {
		case domain.GrantConsumed:
			return domain.ErrGrantConsumed
		case domain.GrantRevoked:
			return domain.ErrGrantRevoked
		}
		if err := scanGrant(tx.QueryRow(ctx, `UPDATE period_reperform_grants SET status = 'REVOKED', revoked_by = $3,
			revoked_at = now(), revoke_reason = $4 WHERE grant_id::text = $1 AND tenant_id = $2 RETURNING `+grantColumns,
			grantID, tenantID, revokedBy, strings.TrimSpace(reason)), &g); err != nil {
			return err
		}
		return s.enqueuePeriodEvent(ctx, tx, "reperform-grant-revoked", "period.reperform_grant_revoked", tenantID,
			g.LegalEntityID, g.FiscalPeriodID, revokedBy, correlationID, grantEvent(&g))
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return &g, nil
}

// ConsumeReperformGrant spends a grant, once, atomically with the period row locked. Order of refusals: scope, state of
// the grant, expiry, issuer independence, the period still accepting activity, the period revision unchanged. The same
// RequestID that already consumed the grant gets the same consumption back, flagged Replayed.
func (s *PgStore) ConsumeReperformGrant(ctx context.Context, grantID string, req domain.ConsumeReperformGrantRequest, consumedBy, correlationID string) (*domain.ReperformGrantConsumption, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out domain.ReperformGrantConsumption
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// Period lock first (same order as issue and every transition), then the grant row.
		var periodID string
		if err := tx.QueryRow(ctx, `SELECT fiscal_period_id::text FROM period_reperform_grants
			WHERE grant_id::text = $1 AND tenant_id = $2`, grantID, tenantID).Scan(&periodID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrGrantNotFound
			}
			return err
		}
		fp, rev, err := lockPeriodForGrant(ctx, tx, tenantID, "", periodID)
		if err != nil {
			return err
		}
		var g domain.ReperformGrant
		if err := scanGrant(tx.QueryRow(ctx, `SELECT `+grantColumns+` FROM period_reperform_grants
			WHERE grant_id::text = $1 AND tenant_id = $2 FOR UPDATE`, grantID, tenantID), &g); err != nil {
			return err
		}
		if g.LegalEntityID != req.LegalEntityID || g.BankAccountID != req.BankAccountID || g.RunID != req.RunID ||
			g.Action != req.Action {
			return domain.ErrGrantScopeMismatch
		}
		switch g.Status {
		case domain.GrantConsumed:
			if g.ConsumeRequestID != nil && *g.ConsumeRequestID == req.RequestID {
				out = domain.ReperformGrantConsumption{Reference: g.GrantID, GrantID: g.GrantID, FiscalPeriodID: g.FiscalPeriodID,
					PeriodRevision: g.PeriodRevision, ConsumedAt: *g.ConsumedAt, Replayed: true}
				return nil
			}
			return domain.ErrGrantConsumed
		case domain.GrantRevoked:
			return domain.ErrGrantRevoked
		}
		now := time.Now().UTC()
		if !now.Before(g.ExpiresAt) {
			return domain.ErrGrantExpired
		}
		if g.IssuedBy == req.RequestedBy || g.IssuedBy == req.ApprovedBy {
			return domain.ErrGrantIssuerNotIndependent
		}
		if !fp.OrdinaryPostingAllowed(now) || rev != g.PeriodRevision {
			return domain.ErrGrantPeriodChanged
		}
		if err := scanGrant(tx.QueryRow(ctx, `UPDATE period_reperform_grants SET status = 'CONSUMED', consumed_by = $3,
			consumed_at = now(), consume_request_id = $4 WHERE grant_id::text = $1 AND tenant_id = $2
			RETURNING `+grantColumns, grantID, tenantID, consumedBy, req.RequestID), &g); err != nil {
			return err
		}
		out = domain.ReperformGrantConsumption{Reference: g.GrantID, GrantID: g.GrantID, FiscalPeriodID: g.FiscalPeriodID,
			PeriodRevision: g.PeriodRevision, ConsumedAt: *g.ConsumedAt}
		return s.enqueuePeriodEvent(ctx, tx, "reperform-grant-consumed", "period.reperform_grant_consumed", tenantID,
			g.LegalEntityID, g.FiscalPeriodID, consumedBy, correlationID, grantEvent(&g))
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			// uq_period_reperform_grants_request: this request id already consumed another grant.
			return nil, domain.ErrGrantConsumed
		}
		return nil, mapPgError(err)
	}
	return &out, nil
}

func grantEvent(g *domain.ReperformGrant) map[string]any {
	return map[string]any{
		"grant_id":         g.GrantID,
		"tenant_id":        g.TenantID,
		"legal_entity_id":  g.LegalEntityID,
		"fiscal_period_id": g.FiscalPeriodID,
		"bank_account_id":  g.BankAccountID,
		"run_id":           g.RunID,
		"action":           g.Action,
		"period_revision":  g.PeriodRevision,
		"status":           g.Status,
		"expires_at":       g.ExpiresAt,
		"timestamp":        time.Now().UTC(),
	}
}

func intervalSeconds(d time.Duration) string {
	return fmt.Sprintf("%d seconds", int64(d/time.Second))
}
