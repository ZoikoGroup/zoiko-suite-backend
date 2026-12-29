//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000107 registers the two actions of the supervised reconciliation of quarantined obligation dispute cases
// (obligation-tracking migration 000012). Both are deny-by-default, each has its own template, and no template holds
// both (maker-checker: the right to propose is not the right to approve), nor any other dispute action.

var quarantineReconcileActions = []string{"OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSE", "OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE"}

func TestMigration000107_QuarantineReconcileActionsDenyByDefaultAndSeparated(t *testing.T) {
	ctx := context.Background()
	var n int
	for _, a := range quarantineReconcileActions {
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = $1 AND active_flag AND risk_tier = 'HIGH'`, a).Scan(&n))
		require.Equal(t, 1, n, a)
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE permitted_actions && ARRAY[$1]::text[]`, a).Scan(&n))
		require.Equal(t, 0, n, "no bundle grants %s by default", a)
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(DISTINCT template_code) FROM role_template_versions WHERE permitted_actions && ARRAY[$1]::text[]`, a).Scan(&n))
		require.Equal(t, 1, n, "exactly one template holds %s (migration 000108 adds a version 2 of the same template with the list read)", a)
	}
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSE']::text[]
		  AND permitted_actions && ARRAY['OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no template can both propose and approve a reconciliation")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && $1::text[]
		  AND permitted_actions && ARRAY['OBLIGATION_DISPUTE_RAISE','OBLIGATION_DISPUTE_REVIEW','OBLIGATION_DISPUTE_ESCALATE','OBLIGATION_DISPUTE_RESOLVE','OBLIGATION_DISPUTE_WITHDRAW','OBLIGATION_DISPUTE_SUCCESSOR_RECORD']::text[]`,
		quarantineReconcileActions).Scan(&n))
	require.Equal(t, 0, n, "no template holds a reconcile action together with another dispute action")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_definitions WHERE template_code LIKE 'OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_%'`).Scan(&n))
	require.Equal(t, 0, n, "the templates are not instantiated for anyone")
	// migration 000107 itself registered no Q3 candidate alias; 000112 (directive E5) registers them later, granted to nothing
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('OBLIGATION_DISPUTE_RECONCILE','OBLIGATION_DISPUTE_DEADLINE_OVERRIDE')`).Scan(&n))
	require.Equal(t, 2, n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE permitted_actions && ARRAY['OBLIGATION_DISPUTE_RECONCILE','OBLIGATION_DISPUTE_DEADLINE_OVERRIDE']::text[]`).Scan(&n))
	require.Equal(t, 0, n)
}

func TestMigration000107_DownRemovesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000107_register_obligation_dispute_quarantine_reconcile_actions.down.sql")
	require.NoError(t, err)
	down94, err := os.ReadFile("../../deployments/migrations/000108_register_material_legal_privilege_actions.down.sql")
	require.NoError(t, err)
	down95, err := os.ReadFile("../../deployments/migrations/000109_register_contract_historical_evidence_read_action.down.sql")
	require.NoError(t, err)
	down96, err := os.ReadFile("../../deployments/migrations/000110_register_tenant_wide_containment_actions.down.sql")
	require.NoError(t, err)
	down97, err := os.ReadFile("../../deployments/migrations/000111_register_cap_table_certification_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down97)) // newest first: 000111, 000110, 000109, 000108, then 000107
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down96))
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down95))
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down94)) // migrations are reverted newest first; 000108 adds version 2 of these templates
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_%'`).Scan(&n))
	require.Equal(t, 0, n)
	for _, keep := range []string{"OBLIGATION_DISPUTE_RESOLVE", "OBLIGATION_DISPUTE_SUCCESSOR_RECORD"} {
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = $1`, keep).Scan(&n))
		require.Equal(t, 1, n, keep)
	}
}
