package store

// BR-11a: the bank-account-to-legal-entity registry (migration 000021).

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// GetBankAccountScope returns the account's recorded scope, or nil if the
// account has never been used in the tenant.
func (s *PgStore) GetBankAccountScope(ctx context.Context, tenantID, bankAccountID string) (*domain.BankAccountScope, error) {
	var sc domain.BankAccountScope
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT legal_entity_id::text, scope_source, conflict
			FROM bank_account_scopes WHERE tenant_id = $1 AND bank_account_id = $2
		`, tenantID, bankAccountID).Scan(&sc.LegalEntityID, &sc.Source, &sc.Conflict)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	return &sc, nil
}

// VerifyBankAccountScope records that BNK-01 (treasury-svc) says the account
// belongs to legalEntityID. An unused account is bound to it; a binding made
// without that check ('first-use', 'legacy-backfill') that agrees is upgraded
// to 'BNK-01'. A binding that DISAGREES with BNK-01, or an account already in
// conflict, is ErrBankAccountScopeConflict: the registry is never silently
// re-pointed ("No Silent State Change"), a person resolves it.
func (s *PgStore) VerifyBankAccountScope(ctx context.Context, tenantID, bankAccountID, legalEntityID string) error {
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO bank_account_scopes (tenant_id, bank_account_id, legal_entity_id, scope_source, verified_at)
			VALUES ($1, $2, $3, 'BNK-01', now())
			ON CONFLICT (tenant_id, bank_account_id) DO NOTHING
		`, tenantID, bankAccountID, legalEntityID); err != nil {
			return err
		}
		var current *string
		var conflict bool
		if err := tx.QueryRow(ctx, `
			SELECT legal_entity_id::text, conflict FROM bank_account_scopes
			WHERE tenant_id = $1 AND bank_account_id = $2 FOR UPDATE
		`, tenantID, bankAccountID).Scan(&current, &conflict); err != nil {
			return err
		}
		if conflict || current == nil || *current != legalEntityID {
			return domain.ErrBankAccountScopeConflict
		}
		_, err := tx.Exec(ctx, `
			UPDATE bank_account_scopes SET scope_source = 'BNK-01', verified_at = now()
			WHERE tenant_id = $1 AND bank_account_id = $2 AND scope_source <> 'BNK-01'
		`, tenantID, bankAccountID)
		return err
	})
	return mapPgError(err)
}
