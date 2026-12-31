//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000094 registers the two actions corporate-actions-svc enforces for parked outbox events and publishes
// OUTBOX_OPERATOR. Recovering events is an operator duty: no register preparer or decider template may hold it.

func TestMigration000094_OutboxRecoveryActions(t *testing.T) {
	ctx := context.Background()
	for action, risk := range map[string]string{"OUTBOX_PARKED_READ": "STANDARD", "OUTBOX_EVENT_REQUEUE": "HIGH"} {
		var gotRisk, description string
		require.NoError(t, ownerPool.QueryRow(ctx,
			`SELECT risk_tier, description FROM permission_definitions WHERE action_name = $1`, action).Scan(&gotRisk, &description), action)
		require.Equal(t, risk, gotRisk, action)
		require.Contains(t, description, "corporate-actions-svc", action)
	}
	var actions []string
	var scope string
	require.NoError(t, ownerPool.QueryRow(ctx,
		`SELECT v.permitted_actions, t.role_scope_type FROM role_template_versions v JOIN role_templates t USING (template_code)
		  WHERE v.template_code = 'OUTBOX_OPERATOR' AND v.template_version = 1`).Scan(&actions, &scope))
	require.ElementsMatch(t, []string{"OUTBOX_PARKED_READ", "OUTBOX_EVENT_REQUEUE"}, actions)
	require.Equal(t, "LEGAL_ENTITY", scope, "authorization is per legal entity")

	// Nobody who prepares or decides on a register change can also recover its events.
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx,
		`SELECT count(*) FROM role_template_versions
		  WHERE template_code <> 'OUTBOX_OPERATOR' AND (permitted_actions && ARRAY['OUTBOX_PARKED_READ','OUTBOX_EVENT_REQUEUE'])`).Scan(&n))
	require.Equal(t, 0, n)
}

func TestMigration000094_DownRemovesOwnActionsAndTemplate(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000094_register_outbox_recovery_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('OUTBOX_PARKED_READ','OUTBOX_EVENT_REQUEUE')`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_templates WHERE template_code = 'OUTBOX_OPERATOR'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE published_by = 'migration:000093'`).Scan(&n))
	require.Equal(t, 3, n, "000093's versions are untouched")
}
