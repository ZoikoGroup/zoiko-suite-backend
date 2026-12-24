//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Migration 000095 registers CONTRACT_HISTORICAL_EVIDENCE_READ (contract-lifecycle-svc quarantine list read): deny-by-default,
// STANDARD, with one single-action template, granted to nothing.

func TestMigration000095_HistoricalEvidenceReadDenyByDefaultSingleTemplate(t *testing.T) {
	ctx := context.Background()
	const action = "CONTRACT_HISTORICAL_EVIDENCE_READ"
	var risk string
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, action).Scan(&risk))
	require.Equal(t, "STANDARD", risk)
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE $1 = ANY(permitted_actions)`, action).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants it")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE $1 = ANY(permitted_actions)`, action).Scan(&n))
	require.Equal(t, 1, n, "exactly one template version holds it")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions v JOIN role_templates t USING (template_code)
		WHERE $1 = ANY(v.permitted_actions) AND v.template_code = 'CONTRACT_HISTORICAL_READER_ROLE' AND v.template_version = 1
		  AND cardinality(v.permitted_actions) = 1 AND t.role_scope_type = 'LEGAL_ENTITY' AND v.published_by = 'migration:000095'`, action).Scan(&n))
	require.Equal(t, 1, n)
	// intake and review templates do not confer it
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE template_code IN ('CONTRACT_HISTORICAL_INTAKE_ROLE','CONTRACT_HISTORICAL_REVIEWER_ROLE') AND $1 = ANY(permitted_actions)`, action).Scan(&n))
	require.Equal(t, 0, n)
	// the 000094 and 000095 actions together: seven registered
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN
		('REGISTER_EVIDENCE_RESTRICT','CONTRACT_JURISDICTION_CERTIFY','CONTRACT_IMPORT','CONTRACT_HISTORICAL_EVIDENCE_INTAKE','CONTRACT_HISTORICAL_EVIDENCE_REVIEW','OBLIGATION_DISPUTE_QUARANTINE_READ','CONTRACT_HISTORICAL_EVIDENCE_READ')`).Scan(&n))
	require.Equal(t, 7, n)
}

func TestMigration000095_DownRemovesOnlyItsOwnAndLeaves000094(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000095_register_contract_historical_evidence_read_action.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'CONTRACT_HISTORICAL_EVIDENCE_READ'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_templates WHERE template_code = 'CONTRACT_HISTORICAL_READER_ROLE'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('CONTRACT_HISTORICAL_EVIDENCE_INTAKE','CONTRACT_HISTORICAL_EVIDENCE_REVIEW','OBLIGATION_DISPUTE_QUARANTINE_READ')`).Scan(&n))
	require.Equal(t, 3, n, "000094's actions are untouched")
}

func TestMigration000095_DownRefusedWhileABundleUsesTheAction(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000095_register_contract_historical_evidence_read_action.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID := "tenant-hist-read-down-" + uuid.NewString()
	roleID := uuid.NewString()
	now := time.Now().UTC()
	_, err = tx.Exec(ctx, `INSERT INTO role_definitions (role_definition_id, tenant_id, role_code, role_name, role_scope_type, status,
		created_by_principal_id, correlation_id, created_at, updated_at) VALUES ($1, $2, 'HIST_READER', 'Hist reader', 'TENANT', 'ACTIVE', 'test', $3, $4, $4)`,
		roleID, tenantID, "corr-role-"+roleID, now)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO permission_bundle_defs (bundle_id, tenant_id, role_definition_id, bundle_code, permitted_actions, active_flag, correlation_id, created_at, updated_at)
		VALUES ($1, $2, $3, 'HIST_READER', ARRAY['CONTRACT_HISTORICAL_EVIDENCE_READ'], TRUE, $4, $5, $5)`,
		uuid.NewString(), tenantID, roleID, "corr-bundle-"+roleID, now)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down))
	require.Error(t, err)
	require.Contains(t, err.Error(), "000095 down refused")
}
