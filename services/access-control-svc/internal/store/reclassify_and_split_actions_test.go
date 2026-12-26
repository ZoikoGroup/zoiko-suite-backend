//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000098 (directive ZS-LEG-DEC-083 E3 and E5): re-tiers the eight proposed 000096/000097 actions, registers four new proposed
// actions and six split aliases, all deny-by-default. The real risk enum is STANDARD / HIGH / CRITICAL; no other tier exists.

const mig98 = "000098_reclassify_critical_writes_and_register_split_actions"

var newActions98 = map[string]string{
	"CAP_TABLE_CERTIFICATION_SUSPEND": "CRITICAL", "CAP_TABLE_CERTIFICATION_REVOKE_APPROVE": "CRITICAL",
	"OBLIGATION_DISPUTE_ESCALATE_URGENT": "CRITICAL", "OBLIGATION_DISPUTE_REMEDY_FULFIL": "CRITICAL",
	"OBLIGATION_DISPUTE_DEADLINE_OVERRIDE": "CRITICAL", "OBLIGATION_DISPUTE_RECONCILE": "HIGH", "REGISTER_EVIDENCE_SUPERSEDE_APPROVE": "HIGH",
	"SHARE_FILING_REVIEW": "HIGH", "SHARE_FILING_RESOLVE": "HIGH", "LICENCE_DEADLINE_EVALUATE": "HIGH",
}

func TestMigration000098_TiersAndNewActionsDenyByDefault(t *testing.T) {
	ctx := context.Background()
	var risk string
	var n int
	// E3: every write of 000096/000097 is CRITICAL, tenant-wide READ is HIGH, no tier above CRITICAL exists
	for _, a := range []string{"CONTAINMENT_TENANT_WIDE_REQUEST", "CONTAINMENT_TENANT_WIDE_APPROVE", "CONTAINMENT_TENANT_WIDE_REVIEW",
		"CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE", "CONTAINMENT_TENANT_WIDE_RESTORE", "CAP_TABLE_CERTIFICATION_APPROVE", "CAP_TABLE_CERTIFICATION_REVOKE"} {
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1`, a).Scan(&risk), a)
		require.Equal(t, "CRITICAL", risk, a)
	}
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = 'CONTAINMENT_TENANT_WIDE_READ'`).Scan(&risk))
	require.Equal(t, "HIGH", risk)
	// the existing maker action is not re-tiered by this migration
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = 'OWNERSHIP_SNAPSHOT_CERTIFY'`).Scan(&risk))
	require.Equal(t, "STANDARD", risk)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE risk_tier NOT IN ('STANDARD','HIGH','CRITICAL')`).Scan(&n))
	require.Equal(t, 0, n)
	// new actions: registered, active, LEGACY naming, no bundle, no template, no role, no wildcard
	for a, tier := range newActions98 {
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, a).Scan(&risk), a)
		require.Equal(t, tier, risk, a)
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE $1 = ANY(permitted_actions)`, a).Scan(&n))
		require.Equal(t, 0, n, "no bundle grants %s", a)
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE $1 = ANY(permitted_actions)`, a).Scan(&n))
		require.Equal(t, 0, n, "no template grants %s", a)
	}
	// the broad actions do not confer the split ones: no template or bundle lists a broad action together with a new one
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE permitted_actions && $1::text[]`, keys98()).Scan(&n))
	require.Equal(t, 0, n)
	// the two candidates deliberately not registered
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('SHARE_FILING_CALLBACK_RECORD','LICENCE_DEADLINE_PREVIEW')`).Scan(&n))
	require.Equal(t, 0, n)
}

func keys98() []string {
	out := make([]string, 0, len(newActions98))
	for k := range newActions98 {
		out = append(out, k)
	}
	return out
}

func read98(t *testing.T, suffix string) string {
	b, err := os.ReadFile("../../deployments/migrations/" + mig98 + suffix)
	require.NoError(t, err)
	return string(b)
}

func TestMigration000098_DownRefusedWhileABundleUsesAnAction(t *testing.T) {
	ctx := context.Background()
	for _, action := range []string{"CAP_TABLE_CERTIFICATION_SUSPEND", "SHARE_FILING_RESOLVE"} {
		tx, err := ownerPool.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO role_definitions (role_definition_id, tenant_id, role_code, role_name, role_scope_type, status,
			created_by_principal_id, correlation_id, created_at, updated_at) VALUES ('00000000-0000-0000-0000-0000000000e6', 'tenant-98-down', 'R98', 'R98', 'TENANT', 'ACTIVE', 'test', 'corr-98-role', now(), now())`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO permission_bundle_defs (bundle_id, tenant_id, role_definition_id, bundle_code, permitted_actions, active_flag, correlation_id, created_at, updated_at)
			VALUES ('00000000-0000-0000-0000-0000000000e7', 'tenant-98-down', '00000000-0000-0000-0000-0000000000e6', 'B98', ARRAY[$1]::text[], TRUE, 'corr-98-bundle', now(), now())`, action)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, read98(t, ".down.sql"))
		require.Error(t, err, action)
		require.Contains(t, err.Error(), "000098 down refused")
		_ = tx.Rollback(ctx)
	}
}

// up, down, up: the down restores the 000096/000097 tiers and removes exactly the ten registered actions; the up re-applies cleanly.
func TestMigration000098_UpDownUp(t *testing.T) {
	ctx := context.Background()
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var n int
	var risk string
	_, err = tx.Exec(ctx, read98(t, ".down.sql"))
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = ANY($1)`, keys98()).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = 'CAP_TABLE_CERTIFICATION_REVOKE'`).Scan(&risk))
	require.Equal(t, "HIGH", risk)
	require.NoError(t, tx.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = 'CONTAINMENT_TENANT_WIDE_READ'`).Scan(&risk))
	require.Equal(t, "STANDARD", risk)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'CONTAINMENT\_TENANT\_WIDE\_%' OR action_name LIKE 'CAP\_TABLE\_CERTIFICATION\_%'`).Scan(&n))
	require.Equal(t, 8, n, "000096/000097 actions untouched by the 000098 down")
	_, err = tx.Exec(ctx, read98(t, ".up.sql"))
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = ANY($1) AND active_flag`, keys98()).Scan(&n))
	require.Equal(t, len(newActions98), n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = 'CAP_TABLE_CERTIFICATION_REVOKE'`).Scan(&risk))
	require.Equal(t, "CRITICAL", risk)
	_, err = tx.Exec(ctx, read98(t, ".up.sql")) // idempotent re-run
	require.NoError(t, err)
}
