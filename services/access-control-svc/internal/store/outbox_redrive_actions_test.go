//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000106 registers the three redrive actions the four Legal outbox services enforce. They are deny-by-default
// and the requesting and approving duties are split into separate templates (maker-checker). The two actions of
// migration 000094 are reused, not re-registered.

func TestMigration000106_OutboxRedriveActionsDenyByDefaultAndSplit(t *testing.T) {
	ctx := context.Background()
	for action, risk := range map[string]string{"OUTBOX_REDRIVE_REQUEST": "HIGH", "OUTBOX_REDRIVE_APPROVE": "CRITICAL", "OUTBOX_REDRIVE_READ": "STANDARD"} {
		var gotRisk string
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, action).Scan(&gotRisk), action)
		require.Equal(t, risk, gotRisk, action)
	}
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs
		WHERE permitted_actions && ARRAY['OUTBOX_REDRIVE_REQUEST','OUTBOX_REDRIVE_APPROVE','OUTBOX_REDRIVE_READ']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants them by default")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE permitted_actions && ARRAY['OUTBOX_REDRIVE_REQUEST']::text[] AND permitted_actions && ARRAY['OUTBOX_REDRIVE_APPROVE']::text[]`).Scan(&n))
	require.Equal(t, 0, n, "no template holds request together with approve")
	// neither new template reaches the single-row requeue or the list action, which stay with OUTBOX_OPERATOR (000094)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE template_code LIKE 'OUTBOX_REDRIVE_%_ROLE' AND permitted_actions && ARRAY['OUTBOX_EVENT_REQUEUE','OUTBOX_PARKED_READ']::text[]`).Scan(&n))
	require.Equal(t, 0, n)
	var scope string
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT role_scope_type FROM role_templates WHERE template_code = 'OUTBOX_REDRIVE_APPROVER_ROLE'`).Scan(&scope))
	require.Equal(t, "LEGAL_ENTITY", scope, "authorization is per legal entity")
	// reused, not re-registered
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('OUTBOX_PARKED_READ','OUTBOX_EVENT_REQUEUE')`).Scan(&n))
	require.Equal(t, 2, n)
}

func TestMigration000106_DownRemovesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000106_register_outbox_redrive_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name LIKE 'OUTBOX_REDRIVE_%'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('OUTBOX_PARKED_READ','OUTBOX_EVENT_REQUEUE')`).Scan(&n))
	require.Equal(t, 2, n, "000094's actions are untouched")
}
