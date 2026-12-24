//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000094 splits five material Legal privileges out of the broad actions (directive S1). They are
// deny-by-default and no broad action confers them.

var material000094 = map[string]string{
	"REGISTER_EVIDENCE_RESTRICT": "HIGH", "CONTRACT_JURISDICTION_CERTIFY": "CRITICAL", "CONTRACT_IMPORT": "HIGH",
	"CONTRACT_HISTORICAL_EVIDENCE_INTAKE": "STANDARD", "CONTRACT_HISTORICAL_EVIDENCE_REVIEW": "HIGH",
	"OBLIGATION_DISPUTE_QUARANTINE_READ": "STANDARD",
}

func TestMigration000094_MaterialPrivilegesDenyByDefaultAndNotConferredByBroadActions(t *testing.T) {
	ctx := context.Background()
	all := []string{}
	for action, risk := range material000094 {
		all = append(all, action)
		var got string
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, action).Scan(&got), action)
		require.Equal(t, risk, got, action)
	}
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE permitted_actions && $1::text[]`, all).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants them by default")
	// the five split actions each have a single-action template of their own; the quarantine read is held only by version 2
	// of the two quarantine reconcile templates (propose / approve), never by a resolve/review/successor role
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && $1::text[] AND published_by <> 'migration:000094'`, all).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && $1::text[] AND cardinality(permitted_actions) <> 1
		  AND NOT (template_version = 2 AND template_code IN ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSER_ROLE','OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVER_ROLE')
		           AND permitted_actions @> ARRAY['OBLIGATION_DISPUTE_QUARANTINE_READ']::text[])`, all).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions @> ARRAY['OBLIGATION_DISPUTE_QUARANTINE_READ']::text[]
		  AND template_code NOT IN ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSER_ROLE','OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVER_ROLE')`).Scan(&n))
	require.Equal(t, 0, n)
	// broad actions do not imply them: no template that holds a broad action also holds a new one
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['REGISTER_EVIDENCE_RECORD','CONTRACT_CREATE','CONTRACT_REVIEW_DECIDE']::text[]
		  AND permitted_actions && $1::text[]`, all).Scan(&n))
	require.Equal(t, 0, n)
	// intake and review never share a template
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions @> ARRAY['CONTRACT_HISTORICAL_EVIDENCE_INTAKE','CONTRACT_HISTORICAL_EVIDENCE_REVIEW']::text[]`).Scan(&n))
	require.Equal(t, 0, n)
	// the broad actions themselves are still registered and unchanged
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('REGISTER_EVIDENCE_RECORD','CONTRACT_CREATE','CONTRACT_REVIEW_DECIDE')`).Scan(&n))
	require.Equal(t, 3, n)
}

func TestMigration000094_DownRemovesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000094_register_material_legal_privilege_actions.down.sql")
	require.NoError(t, err)
	down95, err := os.ReadFile("../../deployments/migrations/000095_register_contract_historical_evidence_read_action.down.sql")
	require.NoError(t, err)
	down96, err := os.ReadFile("../../deployments/migrations/000096_register_tenant_wide_containment_actions.down.sql")
	require.NoError(t, err)
	down97, err := os.ReadFile("../../deployments/migrations/000097_register_cap_table_certification_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down97)) // newest first: 000097, 000096, 000095, then 000094
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down96))
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down95))
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('REGISTER_EVIDENCE_RESTRICT','CONTRACT_JURISDICTION_CERTIFY','CONTRACT_IMPORT','CONTRACT_HISTORICAL_EVIDENCE_INTAKE','CONTRACT_HISTORICAL_EVIDENCE_REVIEW','OBLIGATION_DISPUTE_QUARANTINE_READ')`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSE','OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE')`).Scan(&n))
	require.Equal(t, 2, n, "000093's actions are untouched")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('REGISTER_EVIDENCE_RECORD','CONTRACT_CREATE','CONTRACT_REVIEW_DECIDE')`).Scan(&n))
	require.Equal(t, 3, n, "the broad actions are untouched")
}
