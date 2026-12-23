//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000091 registers the five containment switch actions enforced by board-resolutions-svc and
// contract-lifecycle-svc. They are deny-by-default and each duty has its own template.

var containmentActions = []string{"CONTAINMENT_SWITCH_REQUEST", "CONTAINMENT_SWITCH_APPROVE", "CONTAINMENT_SWITCH_REVIEW", "CONTAINMENT_SWITCH_RESTORE", "CONTAINMENT_SWITCH_READ"}

func TestMigration000091_ContainmentSwitchActionsDenyByDefaultAndSplit(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = ANY($1) AND active_flag`, containmentActions).Scan(&n))
	require.Equal(t, 5, n)
	for action, tier := range map[string]string{"CONTAINMENT_SWITCH_APPROVE": "CRITICAL", "CONTAINMENT_SWITCH_RESTORE": "CRITICAL", "CONTAINMENT_SWITCH_READ": "STANDARD"} {
		var got string
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1`, action).Scan(&got), action)
		require.Equal(t, tier, got, action)
	}
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE permitted_actions && $1::text[]`, containmentActions).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants them by default")
	// no template combines two of the four duties
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions v
		WHERE v.template_code LIKE 'CONTAINMENT_SWITCH_%'
		  AND (SELECT count(*) FROM unnest(v.permitted_actions) a WHERE a <> 'CONTAINMENT_SWITCH_READ') <> 1`).Scan(&n))
	require.Equal(t, 0, n, "every containment template holds exactly one duty (plus read)")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_templates WHERE template_code LIKE 'CONTAINMENT_SWITCH_%_ROLE'`).Scan(&n))
	require.Equal(t, 4, n)
}

func TestMigration000091_DownRemovesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000091_register_containment_switch_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'CONTAINMENT_SWITCH_%'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'SIGNING_AUTHORITY_PROFILE_AUTHOR'`).Scan(&n))
	require.Equal(t, 1, n)
}
