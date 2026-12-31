//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000100 registers RESOLUTION_PROXY_REVOKE, enforced by board-resolutions-svc. It is deny-by-default and
// lives in its own template, apart from the recorder and verifier templates of 000099.

func TestMigration000100_ProxyRevokeRegisteredDenyByDefaultAndApart(t *testing.T) {
	ctx := context.Background()
	var risk string
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = 'RESOLUTION_PROXY_REVOKE' AND active_flag`).Scan(&risk))
	require.Equal(t, "HIGH", risk)

	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE 'RESOLUTION_PROXY_REVOKE' = ANY(permitted_actions)`).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants it by default")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE 'RESOLUTION_PROXY_REVOKE' = ANY(permitted_actions) AND template_code <> 'RESOLUTION_PROXY_REVOKER'`).Scan(&n))
	require.Equal(t, 0, n, "only its own template grants it")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['RESOLUTION_PROXY_REVOKE']::text[]
		  AND permitted_actions && ARRAY['RESOLUTION_PROXY_RECORD','RESOLUTION_PROXY_VERIFY']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no template holds revoke together with record or verify")
}

func TestMigration000100_DownRemovesItsOwnActionAndTemplate(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000100_register_resolution_proxy_revoke_action.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'RESOLUTION_PROXY_REVOKE'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE published_by = 'migration:000100'`).Scan(&n))
	require.Equal(t, 0, n)
	// the 000099 actions are untouched
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'RESOLUTION_PROXY_VERIFY'`).Scan(&n))
	require.Equal(t, 1, n)
}
