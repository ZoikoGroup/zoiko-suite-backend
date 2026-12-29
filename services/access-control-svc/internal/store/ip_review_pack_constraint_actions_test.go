//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000102 registers the three IP review pack constraint actions enforced by contract-lifecycle-svc. They are
// deny-by-default and split into an author template and a certifier template.

func TestMigration000102_IPReviewPackConstraintActionsDenyByDefaultAndSplit(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions
		WHERE action_name IN ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR','IP_REVIEW_PACK_CONSTRAINT_CERTIFY','IP_REVIEW_PACK_CONSTRAINT_RETIRE') AND active_flag`).Scan(&n))
	require.Equal(t, 3, n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs
		WHERE permitted_actions && ARRAY['IP_REVIEW_PACK_CONSTRAINT_AUTHOR','IP_REVIEW_PACK_CONSTRAINT_CERTIFY','IP_REVIEW_PACK_CONSTRAINT_RETIRE']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants them by default")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['IP_REVIEW_PACK_CONSTRAINT_AUTHOR']::text[]
		  AND permitted_actions && ARRAY['IP_REVIEW_PACK_CONSTRAINT_CERTIFY','IP_REVIEW_PACK_CONSTRAINT_RETIRE']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no template holds author together with certify or retire")
}

func TestMigration000102_DownRemovesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000102_register_ip_review_pack_constraint_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'IP_REVIEW_PACK_CONSTRAINT_%'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'SIGNING_AUTHORITY_PROFILE_AUTHOR'`).Scan(&n))
	require.Equal(t, 1, n)
}
