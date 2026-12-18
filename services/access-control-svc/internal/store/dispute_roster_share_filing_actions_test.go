//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000083 registers the actions obligation-tracking-svc, board-resolutions-svc and corporate-actions-svc
// enforce for obligation disputes, voter roster sync, register evidence and share filings, and publishes one template per
// duty so that raising and resolving a dispute, and recording and acknowledging a share filing, are held by different people.

var disputeRosterFilingActions = map[string]string{
	"OBLIGATION_DISPUTE_RAISE":    "STANDARD",
	"OBLIGATION_DISPUTE_REVIEW":   "STANDARD",
	"OBLIGATION_DISPUTE_ESCALATE": "HIGH",
	"OBLIGATION_DISPUTE_RESOLVE":  "HIGH",
	"OBLIGATION_DISPUTE_WITHDRAW": "STANDARD",
	"RESOLUTION_ROSTER_SYNC":      "STANDARD",
	"REGISTER_EVIDENCE_RECORD":    "STANDARD",
	"SHARE_FILING_RECORD":         "STANDARD",
	"SHARE_FILING_ACKNOWLEDGE":    "HIGH",
}

func templateActions(t *testing.T, code string, version int) []string {
	t.Helper()
	var got []string
	require.NoError(t, ownerPool.QueryRow(context.Background(),
		`SELECT permitted_actions FROM role_template_versions WHERE template_code = $1 AND template_version = $2`, code, version).Scan(&got), "%s v%d", code, version)
	return got
}

func TestMigration000083_ActionsRegistered(t *testing.T) {
	ctx := context.Background()
	for action, risk := range disputeRosterFilingActions {
		var gotRisk string
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, action).Scan(&gotRisk), action)
		require.Equal(t, risk, gotRisk, action)
	}
}

func TestMigration000083_TemplateContents(t *testing.T) {
	ctx := context.Background()
	require.ElementsMatch(t, []string{"RESOLUTION_PROPOSE", "RESOLUTION_AMEND_TEXT", "RESOLUTION_ROSTER_SYNC"}, templateActions(t, "RESOLUTION_ADMINISTRATOR", 2))
	require.ElementsMatch(t, []string{"RESOLUTION_PROPOSE", "RESOLUTION_AMEND_TEXT"}, templateActions(t, "RESOLUTION_ADMINISTRATOR", 1), "version 1 is untouched")
	require.ElementsMatch(t, []string{"OBLIGATION_DISPUTE_RAISE", "OBLIGATION_DISPUTE_WITHDRAW"}, templateActions(t, "OBLIGATION_DISPUTE_RAISER", 1))
	require.ElementsMatch(t, []string{"OBLIGATION_DISPUTE_REVIEW", "OBLIGATION_DISPUTE_ESCALATE", "OBLIGATION_DISPUTE_RESOLVE"}, templateActions(t, "OBLIGATION_DISPUTE_REVIEWER", 1))
	require.ElementsMatch(t, []string{"SHARE_FILING_RECORD"}, templateActions(t, "SHARE_FILING_CLERK", 1))
	require.ElementsMatch(t, []string{"SHARE_FILING_ACKNOWLEDGE"}, templateActions(t, "SHARE_FILING_ACKNOWLEDGER", 1))

	// The secretary gains evidence recording and keeps everything it held in version 3.
	v3, v4 := templateActions(t, "CORPORATE_SECRETARY", 3), templateActions(t, "CORPORATE_SECRETARY", 4)
	require.ElementsMatch(t, append(append([]string{}, v3...), "REGISTER_EVIDENCE_RECORD"), v4)
	require.NotContains(t, v4, "SHARE_FILING_RECORD")
	require.NotContains(t, v4, "SHARE_FILING_ACKNOWLEDGE")

	for _, code := range []string{"OBLIGATION_DISPUTE_RAISER", "OBLIGATION_DISPUTE_REVIEWER", "SHARE_FILING_CLERK", "SHARE_FILING_ACKNOWLEDGER"} {
		var scope string
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT role_scope_type FROM role_templates WHERE template_code = $1`, code).Scan(&scope), code)
		require.Equal(t, "LEGAL_ENTITY", scope, code)
	}
}

func TestMigration000083_SeparationOfDuties(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE 'OBLIGATION_DISPUTE_RAISE' = ANY(permitted_actions) AND 'OBLIGATION_DISPUTE_RESOLVE' = ANY(permitted_actions)`).Scan(&n))
	require.Equal(t, 0, n, "no template holds both raise and resolve")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE 'SHARE_FILING_RECORD' = ANY(permitted_actions) AND 'SHARE_FILING_ACKNOWLEDGE' = ANY(permitted_actions)`).Scan(&n))
	require.Equal(t, 0, n, "no template holds both record and acknowledge")
}

func TestMigration000083_DownRemovesOwnActionsAndTemplates(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000083_register_dispute_roster_and_share_filing_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	for action := range disputeRosterFilingActions {
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = $1`, action).Scan(&n))
		require.Equal(t, 0, n, action)
	}
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE published_by = 'migration:000083'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_templates WHERE template_code IN ('OBLIGATION_DISPUTE_RAISER','OBLIGATION_DISPUTE_REVIEWER','SHARE_FILING_CLERK','SHARE_FILING_ACKNOWLEDGER')`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE template_code = 'RESOLUTION_ADMINISTRATOR' AND template_version = 1`).Scan(&n))
	require.Equal(t, 1, n, "version 1 from 000081 is untouched")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE template_code = 'CORPORATE_SECRETARY' AND template_version = 3`).Scan(&n))
	require.Equal(t, 1, n, "version 3 from 000079 is untouched")
}
