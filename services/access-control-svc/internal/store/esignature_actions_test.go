//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000096 registers actions two services already enforced but no bundle could grant, and keeps signer
// authority validation out of the operator template.

var esignActions = []string{
	"ENVELOPE_CREATE", "ENVELOPE_AMEND", "ENVELOPE_STATUS_UPDATE", "ENVELOPE_PROFILE_BIND", "PARTICIPANT_MANAGE", "PARTICIPANT_READ",
	"PROVIDER_ATTEMPT_RECORD", "PROVIDER_ATTEMPT_READ", "PROVIDER_ATTEMPT_RECONCILE", "COMPLETION_EVIDENCE_SEAL",
	"SIGNATURE_PROFILE_CREATE", "SIGNATURE_PROFILE_ACTIVATE", "SIGNATURE_PROFILE_RETIRE", "SIGNATURE_PROFILE_READ", "FILING_REJECT",
}

func TestMigration000096_ActionsRegisteredAndSeparated(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = ANY($1) AND active_flag`, esignActions).Scan(&n))
	require.Equal(t, len(esignActions), n)
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE template_code = 'SIGNATURE_OPERATOR'
		AND 'SIGNER_AUTHORITY_VALIDATE' = ANY(permitted_actions)`).Scan(&n))
	require.Equal(t, 0, n)
}

func TestMigration000096_DownRemovesOwnActionsAndVersions(t *testing.T) {
	ctx := context.Background()
	// 000097 is rolled back first, as a real rollback would.
	later, err := os.ReadFile("../../deployments/migrations/000097_register_dispute_roster_and_share_filing_actions.down.sql")
	require.NoError(t, err)
	down, err := os.ReadFile("../../deployments/migrations/000096_register_esignature_and_filing_reject_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(later))
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = ANY($1)`, esignActions).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE template_code = 'SIGNATURE_OPERATOR'`).Scan(&n))
	require.Equal(t, 1, n, "version 1 from 000095 is untouched")
}
