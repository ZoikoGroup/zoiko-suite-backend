//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000095 registers the actions board-resolutions-svc, contract-lifecycle-svc and esignature-integration-svc
// enforce for LEG-04, LEG-05 and LEG-08 governance, and publishes one template per duty so that preparing and deciding,
// and operating and validating signer authority, can be held by different people.

var leg0408Actions = []string{
	"RESOLUTION_PROPOSE", "RESOLUTION_AMEND_TEXT", "RESOLUTION_MINUTES_APPROVE", "RESOLUTION_EXECUTE", "RESOLUTION_ARCHIVE",
	"CONTRACT_NOVATE", "CONTRACT_ARCHIVE", "CONTRACT_APPROVAL_INVALIDATE", "CONTRACT_REVIEW_DECIDE", "CONTRACT_REVIEW_POLICY_MANAGE",
	"ENVELOPE_SEND", "ENVELOPE_VOID", "SIGNED_ARTIFACT_VERIFY", "ENVELOPE_AUDIT_READ",
	"CERTIFICATE_VALIDATION_RECORD", "CERTIFICATE_VALIDATION_READ", "SIGNER_AUTHORITY_VALIDATE",
}

func TestMigration000095_ActionsRegisteredAndSeparated(t *testing.T) {
	ctx := context.Background()
	for _, a := range leg0408Actions {
		var n int
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = $1 AND active_flag`, a).Scan(&n))
		require.Equal(t, 1, n, a)
	}
	// Signer authority validation is held by exactly one template, and the operator template does not carry it.
	var holders int
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(DISTINCT template_code) FROM role_template_versions WHERE 'SIGNER_AUTHORITY_VALIDATE' = ANY(permitted_actions)`).Scan(&holders))
	require.Equal(t, 1, holders)
	// Preparing and deciding a resolution are held by different templates.
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE 'RESOLUTION_PROPOSE' = ANY(permitted_actions) AND 'RESOLUTION_EXECUTE' = ANY(permitted_actions)`).Scan(&holders))
	require.Equal(t, 0, holders)
}

func TestMigration000095_DownRemovesOwnActionsAndTemplates(t *testing.T) {
	ctx := context.Background()
	// 000096 adds a version to a template 000095 created, so it is rolled back first, as a real rollback would.
	later, err := os.ReadFile("../../deployments/migrations/000096_register_esignature_and_filing_reject_actions.down.sql")
	require.NoError(t, err)
	latest, err := os.ReadFile("../../deployments/migrations/000097_register_dispute_roster_and_share_filing_actions.down.sql")
	require.NoError(t, err)
	down, err := os.ReadFile("../../deployments/migrations/000095_register_leg04_to_leg08_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(latest))
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(later))
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = ANY($1)`, leg0408Actions).Scan(&n))
	require.Equal(t, 0, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE published_by = 'migration:000095'`).Scan(&n))
	require.Equal(t, 0, n)
}
