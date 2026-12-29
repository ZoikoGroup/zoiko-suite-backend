//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migrations 000110 (tenant-wide containment) and 000111 (cap-table certification) register PROPOSED actions, deny-by-default, granted to
// nothing. The tiers are suggestions that IAM has not reviewed.

func TestMigration000110And97_ProposedActionsDenyByDefault(t *testing.T) {
	ctx := context.Background()
	want := map[string]string{
		"CONTAINMENT_TENANT_WIDE_REQUEST": "CRITICAL", "CONTAINMENT_TENANT_WIDE_APPROVE": "CRITICAL", "CONTAINMENT_TENANT_WIDE_REVIEW": "CRITICAL",
		"CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE": "CRITICAL", "CONTAINMENT_TENANT_WIDE_RESTORE": "CRITICAL", "CONTAINMENT_TENANT_WIDE_READ": "HIGH",
		"CAP_TABLE_CERTIFICATION_APPROVE": "CRITICAL", "CAP_TABLE_CERTIFICATION_REVOKE": "CRITICAL", // final tiers after 000112 (directive E3)
	}
	for action, tier := range want {
		var risk string
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, action).Scan(&risk), action)
		require.Equal(t, tier, risk, action)
		var n int
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE $1 = ANY(permitted_actions)`, action).Scan(&n))
		require.Equal(t, 0, n, "no bundle grants %s", action)
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_definitions WHERE template_code IN
			(SELECT template_code FROM role_template_versions WHERE $1 = ANY(permitted_actions))`, action).Scan(&n))
		require.Equal(t, 0, n, "no role is instantiated from a template holding %s", action)
	}
	// each privileged duty is in exactly one template; READ is in the five containment templates
	var n int
	for action := range want {
		if action == "CONTAINMENT_TENANT_WIDE_READ" {
			continue
		}
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE $1 = ANY(permitted_actions)`, action).Scan(&n))
		require.Equal(t, 1, n, action)
	}
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE 'CONTAINMENT_TENANT_WIDE_READ' = ANY(permitted_actions)`).Scan(&n))
	require.Equal(t, 5, n)
	// the per-entity switch templates and the maker action do not confer the new actions
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE template_code LIKE 'CONTAINMENT\_SWITCH\_%'
		AND permitted_actions && ARRAY['CONTAINMENT_TENANT_WIDE_REQUEST','CONTAINMENT_TENANT_WIDE_APPROVE','CONTAINMENT_TENANT_WIDE_REVIEW','CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE','CONTAINMENT_TENANT_WIDE_RESTORE','CONTAINMENT_TENANT_WIDE_READ','CAP_TABLE_CERTIFICATION_APPROVE','CAP_TABLE_CERTIFICATION_REVOKE']`).Scan(&n))
	require.Equal(t, 0, n)
	// no template holds two privileged duties
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE published_by IN ('migration:000110','migration:000111')
		  AND cardinality(ARRAY(SELECT a FROM unnest(permitted_actions) a WHERE a NOT IN ('CONTAINMENT_TENANT_WIDE_READ'))) > 1`).Scan(&n))
	require.Equal(t, 0, n)
	// containment templates are TENANT scope, cap-table templates LEGAL_ENTITY scope
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_templates WHERE template_code LIKE 'CONTAINMENT\_TENANT\_WIDE\_%\_ROLE' AND role_scope_type = 'TENANT'`).Scan(&n))
	require.Equal(t, 5, n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_templates WHERE template_code IN ('CAP_TABLE_CERTIFIER_ROLE','CAP_TABLE_CERTIFICATION_REVOKER_ROLE') AND role_scope_type = 'LEGAL_ENTITY'`).Scan(&n))
	require.Equal(t, 2, n)
}

func TestMigration000111Then96_DownsRemoveOnlyTheirOwnNewestFirst(t *testing.T) {
	ctx := context.Background()
	down97, err := os.ReadFile("../../deployments/migrations/000111_register_cap_table_certification_actions.down.sql")
	require.NoError(t, err)
	down96, err := os.ReadFile("../../deployments/migrations/000110_register_tenant_wide_containment_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var n int
	_, err = tx.Exec(ctx, string(down97)) // newest first: 000111, then 000110
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('CAP_TABLE_CERTIFICATION_APPROVE','CAP_TABLE_CERTIFICATION_REVOKE')`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'CONTAINMENT\_TENANT\_WIDE\_%'`).Scan(&n))
	require.Equal(t, 6, n, "000110's actions are untouched by the 000111 down")
	_, err = tx.Exec(ctx, string(down96))
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'CONTAINMENT\_TENANT\_WIDE\_%'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'CONTAINMENT\_SWITCH\_%'`).Scan(&n))
	require.Equal(t, 5, n, "000105's per-entity actions are untouched")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_templates WHERE template_code LIKE 'CONTAINMENT\_SWITCH\_%\_ROLE'`).Scan(&n))
	require.Equal(t, 4, n)
}

func TestMigration000110_DownRefusedWhileABundleUsesAnAction(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000110_register_tenant_wide_containment_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID := "tenant-tw-down-" + "x"
	_, err = tx.Exec(ctx, `INSERT INTO role_definitions (role_definition_id, tenant_id, role_code, role_name, role_scope_type, status,
		created_by_principal_id, correlation_id, created_at, updated_at) VALUES ('00000000-0000-0000-0000-0000000000f6', $1, 'TW_READER', 'Tw reader', 'TENANT', 'ACTIVE', 'test', 'corr-tw-role', now(), now())`, tenantID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO permission_bundle_defs (bundle_id, tenant_id, role_definition_id, bundle_code, permitted_actions, active_flag, correlation_id, created_at, updated_at)
		VALUES ('00000000-0000-0000-0000-0000000000f7', $1, '00000000-0000-0000-0000-0000000000f6', 'TW_READER', ARRAY['CONTAINMENT_TENANT_WIDE_READ'], TRUE, 'corr-tw-bundle', now(), now())`, tenantID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down))
	require.Error(t, err)
	require.Contains(t, err.Error(), "000110 down refused")
}

// up, down, up: 000111 and 000110 are reverted newest first and re-applied, ending with the same registered set and no grants.
func TestMigration000110And97_UpDownUp(t *testing.T) {
	ctx := context.Background()
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		require.NoError(t, err)
		return string(b)
	}
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	for _, f := range []string{"000111_register_cap_table_certification_actions.down.sql", "000110_register_tenant_wide_containment_actions.down.sql",
		"000110_register_tenant_wide_containment_actions.up.sql", "000111_register_cap_table_certification_actions.up.sql"} {
		_, err = tx.Exec(ctx, read(f))
		require.NoError(t, err, f)
	}
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'CONTAINMENT\_TENANT\_WIDE\_%' OR action_name IN ('CAP_TABLE_CERTIFICATION_APPROVE','CAP_TABLE_CERTIFICATION_REVOKE')`).Scan(&n))
	require.Equal(t, 8, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE published_by IN ('migration:000110','migration:000111')`).Scan(&n))
	require.Equal(t, 7, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE permitted_actions && ARRAY['CONTAINMENT_TENANT_WIDE_REQUEST','CAP_TABLE_CERTIFICATION_APPROVE']`).Scan(&n))
	require.Equal(t, 0, n)
}
