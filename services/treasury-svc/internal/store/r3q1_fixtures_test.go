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

// seedFeePolicy records an ACTIVE fee policy covering every amount a fixture transfer uses, for the bank of the
// transfer's source account, as an approved register entry would be, unless one covers it already.
func seedFeePolicy(ctx context.Context, tenantID, sourceAccountID, currency, bearer string) error {
	var id string
	err := testPool.QueryRow(ctx, `
		INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max, charge_bearer, fee_method, max_fee,
			effective_from, effective_to, evidence_ref, contract_ref, reason, request_key, proposed_by)
		SELECT a.tenant_id, a.legal_entity_id, a.bank_identifier, $3::text, $3::text, 0, 9999999999999999, $4::text, 'CAPPED', 1,
		       DATE '2000-01-01', DATE '2999-12-31', 'fixture-evidence', 'fixture-contract', 'test fixture', 'fixture-' || gen_random_uuid(), 'fixture-proposer'
		  FROM bank_accounts a
		 WHERE a.tenant_id = $1::text AND a.bank_account_id::text = $2::text
		   AND NOT EXISTS (SELECT 1 FROM transfer_fee_policies f WHERE f.tenant_id = a.tenant_id AND f.legal_entity_id = a.legal_entity_id
		                   AND f.source_bank_id = a.bank_identifier AND f.currency_code = $3::text AND f.charge_bearer = $4::text AND f.status IN ('ACTIVE', 'PENDING_APPROVAL'))
		RETURNING policy_id::text`, tenantID, sourceAccountID, currency, bearer).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = testPool.Exec(ctx, `UPDATE transfer_fee_policies SET status = 'ACTIVE', decided_by = 'fixture-approver', decided_at = now() WHERE policy_id::text = $1`, id)
	return err
}

// storeTestRail is the certified rail calendar profile approvals and releases in these tests relied on (TR-15b4b): the
// handler asks banking-connector-svc for it; the store records what it is given.
var storeTestRail = domain.RailCalendarEvidence{ProfileID: "rail-profile-test", ProfileDigest: "v1:sha256:test"}

// approveTyped approves a transfer as ApproveTreasuryTransfer does, after seeding the enablements its type needs for
// its paying (and, for INTERCOMPANY_FUNDING, receiving) entity, under storeTestRail unless the test names another. A
// transfer with no type is approved as it is (refused).
func approveTyped(ctx context.Context, p domain.ApproveTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	if !p.Rail.Bound() {
		p.Rail = storeTestRail
	}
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
	if t, err := testStore.GetTreasuryTransfer(ctx, p.TenantID, p.TransferID); err == nil && t.ChargeBearer != "" {
		if err := seedFeePolicy(ctx, p.TenantID, t.SourceBankAccountID, t.CurrencyCode, t.ChargeBearer); err != nil {
			return nil, err
		}
	}
	return testStore.ApproveTreasuryTransfer(ctx, p)
}
