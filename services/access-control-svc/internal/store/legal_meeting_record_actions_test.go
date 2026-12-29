//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000093 registers actions two services enforce (board-resolutions-svc meeting transitions and
// corporate-actions-svc corporate record) and publishes version 3 of three role templates. The preparer and the
// decider must stay different templates.

func TestMigration000093_MeetingAndCorporateRecordActions(t *testing.T) {
	ctx := context.Background()
	registered := map[string]struct{ owner, risk string }{
		"MEETING_START":             {"board-resolutions-svc", "STANDARD"},
		"MEETING_ADJOURN":           {"board-resolutions-svc", "STANDARD"},
		"MEETING_RESUME":            {"board-resolutions-svc", "STANDARD"},
		"MEETING_CANCEL":            {"board-resolutions-svc", "HIGH"},
		"MEETING_COMPLETE":          {"board-resolutions-svc", "STANDARD"},
		"CORPORATE_RECORD_CREATE":   {"corporate-actions-svc", "STANDARD"},
		"CORPORATE_RECORD_READ":     {"corporate-actions-svc", "STANDARD"},
		"CORPORATE_RECORD_APPROVE":  {"corporate-actions-svc", "HIGH"},
		"CORPORATE_RECORD_FILE":     {"corporate-actions-svc", "STANDARD"},
		"CORPORATE_RECORD_EFFECT":   {"corporate-actions-svc", "HIGH"},
		"CORPORATE_RECORD_WITHDRAW": {"corporate-actions-svc", "HIGH"},
	}
	for action, want := range registered {
		var risk, description string
		require.NoError(t, ownerPool.QueryRow(ctx,
			`SELECT risk_tier, description FROM permission_definitions WHERE action_name = $1`, action).Scan(&risk, &description), action)
		require.Equal(t, want.risk, risk, action)
		require.Contains(t, description, want.owner, action)
	}

	has := func(template string, version int, action string) bool {
		var n int
		require.NoError(t, ownerPool.QueryRow(ctx,
			`SELECT count(*) FROM role_template_versions WHERE template_code = $1 AND template_version = $2 AND $3 = ANY(permitted_actions)`,
			template, version, action).Scan(&n))
		return n == 1
	}
	for _, a := range []string{"MEETING_START", "MEETING_ADJOURN", "MEETING_RESUME", "MEETING_COMPLETE", "CORPORATE_RECORD_CREATE", "CORPORATE_RECORD_FILE", "CORPORATE_RECORD_READ"} {
		require.True(t, has("CORPORATE_SECRETARY", 3, a), "secretary should hold %s", a)
	}
	for _, a := range []string{"MEETING_CANCEL", "CORPORATE_RECORD_APPROVE", "CORPORATE_RECORD_EFFECT", "CORPORATE_RECORD_WITHDRAW", "CORPORATE_RECORD_READ"} {
		require.True(t, has("CORPORATE_REGISTER_APPROVER", 3, a), "approver should hold %s", a)
	}
	require.True(t, has("LEGAL_REGISTER_READER", 3, "CORPORATE_RECORD_READ"))

	// Separation of duties: the preparer cannot decide, the approver cannot prepare.
	for _, a := range []string{"MEETING_CANCEL", "CORPORATE_RECORD_APPROVE", "CORPORATE_RECORD_EFFECT", "CORPORATE_RECORD_WITHDRAW"} {
		require.False(t, has("CORPORATE_SECRETARY", 3, a), "secretary must not hold %s", a)
	}
	for _, a := range []string{"CORPORATE_RECORD_CREATE", "CORPORATE_RECORD_FILE"} {
		require.False(t, has("CORPORATE_REGISTER_APPROVER", 3, a), "approver must not hold %s", a)
	}
	// The reader is read-only.
	for a := range registered {
		if a != "CORPORATE_RECORD_READ" {
			require.False(t, has("LEGAL_REGISTER_READER", 3, a), "reader must not hold %s", a)
		}
	}
}

func TestMigration000093_DownRemovesOwnActionsAndTemplates(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000093_register_meeting_and_corporate_record_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name IN ('MEETING_START','CORPORATE_RECORD_CREATE')`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE published_by = 'migration:000093'`).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE published_by = 'migration:000092'`).Scan(&n))
	require.Equal(t, 3, n, "000092's versions are untouched")
}
