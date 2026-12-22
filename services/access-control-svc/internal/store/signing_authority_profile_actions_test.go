//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000087 registers the three signing-authority-profile actions enforced by contract-lifecycle-svc. They are
// deny-by-default and split into an author template and an approver template.

func TestMigration000087_SigningAuthorityActionsDenyByDefaultAndSplit(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions
		WHERE action_name IN ('SIGNING_AUTHORITY_PROFILE_AUTHOR','SIGNING_AUTHORITY_PROFILE_APPROVE','SIGNING_AUTHORITY_PROFILE_RETIRE') AND active_flag`).Scan(&n))
	require.Equal(t, 3, n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs
		WHERE permitted_actions && ARRAY['SIGNING_AUTHORITY_PROFILE_AUTHOR','SIGNING_AUTHORITY_PROFILE_APPROVE','SIGNING_AUTHORITY_PROFILE_RETIRE']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants them by default")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['SIGNING_AUTHORITY_PROFILE_AUTHOR']::text[]
		  AND permitted_actions && ARRAY['SIGNING_AUTHORITY_PROFILE_APPROVE','SIGNING_AUTHORITY_PROFILE_RETIRE']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no template holds author together with approve or retire")
}

func TestMigration000087_DownRemovesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000087_register_signing_authority_profile_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'SIGNING_AUTHORITY_PROFILE_%'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'RESOLUTION_PROXY_REVOKE'`).Scan(&n))
	require.Equal(t, 1, n)
}
