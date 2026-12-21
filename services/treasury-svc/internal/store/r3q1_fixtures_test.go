//go:build integration

package store_test

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

// typeFor is the governed type that fits a transfer's accounts (ZS-FIN-CTO-003 Q2), for fixtures.
func typeFor(crossEntity bool) string {
	if crossEntity {
		return domain.TransferTypeIntercompanyFund
	}
	return domain.TransferTypeSweep
}

// seedTypeEnablement records an ACTIVE enablement of transferType for the entity, as an approved register entry would
// be (proposed by one fixture principal, approved by another), unless one is active already.
func seedTypeEnablement(ctx context.Context, tenantID, entity, transferType string) error {
	var id string
	err := testPool.QueryRow(ctx, `
		INSERT INTO transfer_type_enablements (tenant_id, legal_entity_id, transfer_type, version, evidence_ref, reason, request_key, proposed_by)
		SELECT $1::text, $2::text, $3::text, COALESCE((SELECT max(version) FROM transfer_type_enablements WHERE tenant_id = $1::text AND legal_entity_id = $2::text AND transfer_type = $3::text), 0) + 1,
		       'fixture-evidence', 'test fixture', 'fixture-' || gen_random_uuid(), 'fixture-proposer'
		WHERE NOT EXISTS (SELECT 1 FROM transfer_type_enablements WHERE tenant_id = $1::text AND legal_entity_id = $2::text AND transfer_type = $3::text AND status IN ('ACTIVE', 'PENDING_APPROVAL'))
		RETURNING enablement_id::text`, tenantID, entity, transferType).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // already enabled
	}
	if err != nil {
		return err
	}
	_, err = testPool.Exec(ctx, `UPDATE transfer_type_enablements SET status = 'ACTIVE', decided_by = 'fixture-approver', decided_at = now()
		WHERE enablement_id::text = $1`, id)
	return err
}

// approveTyped approves a transfer as ApproveTreasuryTransfer does, after seeding the enablements its type needs for
// its paying (and, for INTERCOMPANY_FUNDING, receiving) entity. A transfer with no type is approved as it is (refused).
func approveTyped(ctx context.Context, p domain.ApproveTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	if t, err := testStore.GetTreasuryTransfer(ctx, p.TenantID, p.TransferID); err == nil && t.TransferType != "" {
		for _, acct := range []string{t.SourceBankAccountID, t.TargetBankAccountID} {
			var entity string
			if err := testPool.QueryRow(ctx, `SELECT legal_entity_id FROM bank_accounts WHERE tenant_id = $1 AND bank_account_id::text = $2`, p.TenantID, acct).Scan(&entity); err != nil {
				return nil, err
			}
			if err := seedTypeEnablement(ctx, p.TenantID, entity, t.TransferType); err != nil {
				return nil, err
			}
		}
	}
	return testStore.ApproveTreasuryTransfer(ctx, p)
}
