//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000113 (directive B9 / Q8, E5 pattern): registers the PROPOSED action OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE, deny-by-default, granted
// to nothing. The tier (HIGH) is a suggestion that IAM has not reviewed.

const (
	mig99    = "000113_register_dispute_withdrawal_review_decide_action"
	action99 = "OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE"
)

func read99(t *testing.T, suffix string) string {
	b, err := os.ReadFile("../../deployments/migrations/" + mig99 + suffix)
	require.NoError(t, err)
	return string(b)
}

func TestMigration000113_WithdrawalReviewDecideDenyByDefault(t *testing.T) {
	ctx := context.Background()
	var risk string
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, action99).Scan(&risk))
	require.Equal(t, "HIGH", risk)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE $1 = ANY(permitted_actions)`, action99).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants the action")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE $1 = ANY(permitted_actions)`, action99).Scan(&n))
	require.Equal(t, 0, n, "no role template grants the action")
	// the legacy withdrawal action does not confer it: no template lists the two together
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE $1 = ANY(permitted_actions) AND 'OBLIGATION_DISPUTE_WITHDRAW' = ANY(permitted_actions)`, action99).Scan(&n))
	require.Equal(t, 0, n)
}

func TestMigration000113_DownRefusedWhileABundleUsesTheAction(t *testing.T) {
	ctx := context.Background()
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `INSERT INTO role_definitions (role_definition_id, tenant_id, role_code, role_name, role_scope_type, status,
		created_by_principal_id, correlation_id, created_at, updated_at) VALUES ('00000000-0000-0000-0000-0000000000f6', 'tenant-99-down', 'R99', 'R99', 'TENANT', 'ACTIVE', 'test', 'corr-99-role', now(), now())`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO permission_bundle_defs (bundle_id, tenant_id, role_definition_id, bundle_code, permitted_actions, active_flag, correlation_id, created_at, updated_at)
		VALUES ('00000000-0000-0000-0000-0000000000f7', 'tenant-99-down', '00000000-0000-0000-0000-0000000000f6', 'B99', ARRAY[$1]::text[], TRUE, 'corr-99-bundle', now(), now())`, action99)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, read99(t, ".down.sql"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "000113 down refused")
}

// up, down, up: the down removes exactly the one action; the up re-applies cleanly and is idempotent.
func TestMigration000113_UpDownUp(t *testing.T) {
	ctx := context.Background()
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var n int
	_, err = tx.Exec(ctx, read99(t, ".down.sql"))
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = $1`, action99).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'OBLIGATION_DISPUTE_WITHDRAW'`).Scan(&n))
	require.Equal(t, 1, n, "the legacy action is untouched")
	_, err = tx.Exec(ctx, read99(t, ".up.sql"))
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = $1 AND active_flag`, action99).Scan(&n))
	require.Equal(t, 1, n)
	_, err = tx.Exec(ctx, read99(t, ".up.sql"))
	require.NoError(t, err)
}
