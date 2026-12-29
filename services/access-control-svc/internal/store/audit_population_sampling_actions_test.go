//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000098 registers the five actions evidence-manifest-svc enforces for audit populations and sampling. They are
// registered deny-by-default: nothing grants them except three templates that keep design and execution apart.

var auditSamplingActions = map[string]string{
	"AUDIT_POPULATION_WRITE": "HIGH",
	"AUDIT_POPULATION_READ":  "STANDARD",
	"SAMPLE_DESIGN_WRITE":    "HIGH",
	"SAMPLE_DESIGN_READ":     "STANDARD",
	"SAMPLE_EXECUTE":         "HIGH",
}

func TestMigration000098_ActionsRegistered(t *testing.T) {
	ctx := context.Background()
	for action, risk := range auditSamplingActions {
		var gotRisk string
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, action).Scan(&gotRisk), action)
		require.Equal(t, risk, gotRisk, action)
	}
}

func TestMigration000098_TemplateContentsAndSeparation(t *testing.T) {
	ctx := context.Background()
	require.ElementsMatch(t, []string{"AUDIT_POPULATION_WRITE", "AUDIT_POPULATION_READ"}, templateActions(t, "AUDIT_POPULATION_DESIGNER", 1))
	require.ElementsMatch(t, []string{"SAMPLE_DESIGN_WRITE", "SAMPLE_DESIGN_READ", "AUDIT_POPULATION_READ"}, templateActions(t, "AUDIT_SAMPLE_DESIGNER", 1))
	require.ElementsMatch(t, []string{"SAMPLE_EXECUTE", "SAMPLE_DESIGN_READ", "AUDIT_POPULATION_READ"}, templateActions(t, "AUDIT_SAMPLE_EXECUTOR", 1))

	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE 'SAMPLE_EXECUTE' = ANY(permitted_actions)
		  AND ('SAMPLE_DESIGN_WRITE' = ANY(permitted_actions) OR 'AUDIT_POPULATION_WRITE' = ANY(permitted_actions))`).Scan(&n))
	require.Equal(t, 0, n, "no template holds an execute and a design/write action")
}

func TestMigration000098_DenyByDefault(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs b
		WHERE b.permitted_actions && ARRAY['AUDIT_POPULATION_WRITE','AUDIT_POPULATION_READ','SAMPLE_DESIGN_WRITE','SAMPLE_DESIGN_READ','SAMPLE_EXECUTE']`).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants the audit actions by default")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE published_by <> 'migration:000098'
		  AND permitted_actions && ARRAY['AUDIT_POPULATION_WRITE','AUDIT_POPULATION_READ','SAMPLE_DESIGN_WRITE','SAMPLE_DESIGN_READ','SAMPLE_EXECUTE']`).Scan(&n))
	require.Equal(t, 0, n, "no other template grants the audit actions")
}

func TestMigration000098_DownRemovesOwnActionsAndTemplates(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000098_register_audit_population_and_sampling_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	for action := range auditSamplingActions {
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = $1`, action).Scan(&n))
		require.Equal(t, 0, n, action)
	}
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_templates WHERE template_code IN ('AUDIT_POPULATION_DESIGNER','AUDIT_SAMPLE_DESIGNER','AUDIT_SAMPLE_EXECUTOR')`).Scan(&n))
	require.Equal(t, 0, n)
}
