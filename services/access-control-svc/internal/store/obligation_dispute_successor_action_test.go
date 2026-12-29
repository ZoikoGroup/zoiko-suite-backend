//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000104 registers the one new action of the obligation dispute Q8 work: recording a successor decision that
// corrects a finalised dispute decision. It is deny-by-default, has its own template, and is not bundled with the
// existing dispute actions (the right to resolve a case is not the right to rewrite a decision).

func TestMigration000104_SuccessorActionDenyByDefaultAndSeparateFromResolve(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions
		WHERE action_name = 'OBLIGATION_DISPUTE_SUCCESSOR_RECORD' AND active_flag AND risk_tier = 'HIGH'`).Scan(&n))
	require.Equal(t, 1, n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs
		WHERE permitted_actions && ARRAY['OBLIGATION_DISPUTE_SUCCESSOR_RECORD']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants it by default")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['OBLIGATION_DISPUTE_SUCCESSOR_RECORD']::text[]`).Scan(&n))
	require.Equal(t, 1, n, "exactly one template holds it")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['OBLIGATION_DISPUTE_SUCCESSOR_RECORD']::text[]
		  AND permitted_actions && ARRAY['OBLIGATION_DISPUTE_RAISE','OBLIGATION_DISPUTE_REVIEW','OBLIGATION_DISPUTE_ESCALATE','OBLIGATION_DISPUTE_RESOLVE','OBLIGATION_DISPUTE_WITHDRAW']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no template holds the successor action together with any other dispute action")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_definitions WHERE template_code = 'OBLIGATION_DISPUTE_SUCCESSOR_ADJUDICATOR_ROLE'`).Scan(&n))
	require.Equal(t, 0, n, "the template is not instantiated for anyone")
}

func TestMigration000104_DownRemovesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000104_register_obligation_dispute_successor_action.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'OBLIGATION_DISPUTE_SUCCESSOR_RECORD'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = 'OBLIGATION_DISPUTE_RESOLVE'`).Scan(&n))
	require.Equal(t, 1, n)
}
