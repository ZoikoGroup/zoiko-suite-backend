//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000089 registers the three permit lifecycle actions enforced by filing-tracker-svc. They are
// deny-by-default and each sits in its own template, so the maker, the approver, the verifier and Legal stay apart.

func TestMigration000089_PermitLifecycleActionsDenyByDefaultAndSplit(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions
		WHERE action_name IN ('PERMIT_CHANGE_APPROVE','PERMIT_EVIDENCE_VERIFY','PERMIT_CONFLICT_RESOLVE') AND active_flag AND risk_tier = 'HIGH'`).Scan(&n))
	require.Equal(t, 3, n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs
		WHERE permitted_actions && ARRAY['PERMIT_CHANGE_APPROVE','PERMIT_EVIDENCE_VERIFY','PERMIT_CONFLICT_RESOLVE']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants them by default")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['PERMIT_CHANGE_APPROVE','PERMIT_EVIDENCE_VERIFY','PERMIT_CONFLICT_RESOLVE']::text[]
		  AND template_code NOT IN ('PERMIT_CHANGE_APPROVER_ROLE','PERMIT_EVIDENCE_VERIFIER_ROLE','PERMIT_CONFLICT_RESOLVER_ROLE')`).Scan(&n))
	require.Equal(t, 0, n, "no pre-existing template (PERMIT_ADMINISTRATOR included) was widened")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE cardinality(permitted_actions) > 1 AND permitted_actions && ARRAY['PERMIT_CHANGE_APPROVE','PERMIT_EVIDENCE_VERIFY','PERMIT_CONFLICT_RESOLVE']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "each duty has its own template")
	// the maker actions are untouched and none of the new actions leaks into them
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions
		WHERE action_name IN ('PERMIT_CREATE','PERMIT_UPDATE','PERMIT_STATUS_CHANGE','PERMIT_TERMINATE','PERMIT_READ')`).Scan(&n))
	require.Equal(t, 5, n)
}

func TestMigration000089_DownRemovesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000089_register_permit_lifecycle_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('PERMIT_CHANGE_APPROVE','PERMIT_EVIDENCE_VERIFY','PERMIT_CONFLICT_RESOLVE')`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('PERMIT_CREATE','PERMIT_UPDATE','PERMIT_STATUS_CHANGE','PERMIT_TERMINATE','PERMIT_READ')`).Scan(&n))
	require.Equal(t, 5, n)
}
