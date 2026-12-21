//go:build integration

package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Migration 000085 registers the actions board-resolutions-svc and contract-lifecycle-svc enforce for voting policies,
// identity bindings, proxies, external adoption, execution policies and evidence, and IP review cadence policies.

var votingExecIPActions = map[string]string{
	"VOTING_POLICY_CREATE": "STANDARD", "VOTING_POLICY_APPROVE": "HIGH", "VOTING_POLICY_RETIRE": "HIGH",
	"IDENTITY_BINDING_RECORD": "STANDARD", "IDENTITY_BINDING_VERIFY": "HIGH", "IDENTITY_BINDING_REVOKE": "HIGH", "IDENTITY_BINDING_READ": "STANDARD",
	"RESOLUTION_PROXY_RECORD": "STANDARD", "RESOLUTION_PROXY_VERIFY": "HIGH", "RESOLUTION_RESTART_VOTING": "HIGH",
	"RESOLUTION_EXTERNAL_ADOPTION_RECORD": "STANDARD", "RESOLUTION_EXTERNAL_ADOPTION_VERIFY": "HIGH",
	"CONTRACT_EXECUTION_POLICY_AUTHOR": "STANDARD", "CONTRACT_EXECUTION_POLICY_APPROVE": "HIGH", "CONTRACT_EXECUTION_POLICY_RETIRE": "HIGH",
	"CONTRACT_EXECUTION_EVIDENCE_SUBMIT": "STANDARD", "CONTRACT_EXECUTION_EVIDENCE_REVIEW": "HIGH",
	"IP_REVIEW_POLICY_AUTHOR": "STANDARD", "IP_REVIEW_POLICY_APPROVE": "HIGH", "IP_REVIEW_POLICY_RETIRE": "HIGH", "IP_REVIEW_POLICY_BACKFILL": "HIGH",
}

// Each pair is the two sides of a maker-checker; no 000085 template may hold one action from each side.
var votingExecIPPairs = [][2][]string{
	{{"VOTING_POLICY_CREATE"}, {"VOTING_POLICY_APPROVE", "VOTING_POLICY_RETIRE"}},
	{{"IDENTITY_BINDING_RECORD"}, {"IDENTITY_BINDING_VERIFY", "IDENTITY_BINDING_REVOKE"}},
	{{"RESOLUTION_PROXY_RECORD"}, {"RESOLUTION_PROXY_VERIFY"}},
	{{"RESOLUTION_EXTERNAL_ADOPTION_RECORD"}, {"RESOLUTION_EXTERNAL_ADOPTION_VERIFY"}},
	{{"CONTRACT_EXECUTION_POLICY_AUTHOR"}, {"CONTRACT_EXECUTION_POLICY_APPROVE", "CONTRACT_EXECUTION_POLICY_RETIRE"}},
	{{"CONTRACT_EXECUTION_EVIDENCE_SUBMIT"}, {"CONTRACT_EXECUTION_EVIDENCE_REVIEW"}},
	{{"IP_REVIEW_POLICY_AUTHOR"}, {"IP_REVIEW_POLICY_APPROVE", "IP_REVIEW_POLICY_RETIRE", "IP_REVIEW_POLICY_BACKFILL"}},
}

func allVotingExecIPActions() []string {
	out := make([]string, 0, len(votingExecIPActions))
	for a := range votingExecIPActions {
		out = append(out, a)
	}
	return out
}

func TestMigration000085_ActionsRegistered(t *testing.T) {
	ctx := context.Background()
	for action, risk := range votingExecIPActions {
		var gotRisk string
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT risk_tier FROM permission_definitions WHERE action_name = $1 AND active_flag`, action).Scan(&gotRisk), action)
		require.Equal(t, risk, gotRisk, action)
	}
}

func TestMigration000085_MakerCheckerSeparationAndDenyByDefault(t *testing.T) {
	ctx := context.Background()
	var n int
	for _, pair := range votingExecIPPairs {
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
			WHERE permitted_actions && $1::text[] AND permitted_actions && $2::text[]`, pair[0], pair[1]).Scan(&n))
		require.Equal(t, 0, n, "no template holds both sides of %v / %v", pair[0], pair[1])
	}
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM permission_bundle_defs WHERE permitted_actions && $1::text[]`, allVotingExecIPActions()).Scan(&n))
	require.Equal(t, 0, n, "no bundle grants these actions by default")
	require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
		WHERE published_by <> 'migration:000085' AND permitted_actions && $1::text[]`, allVotingExecIPActions()).Scan(&n))
	require.Equal(t, 0, n, "no other template grants these actions")
}

func TestMigration000085_EveryActionIsInATemplate(t *testing.T) {
	ctx := context.Background()
	for action := range votingExecIPActions {
		var n int
		require.NoError(t, ownerPool.QueryRow(ctx, `SELECT count(*) FROM role_template_versions
			WHERE published_by = 'migration:000085' AND $1 = ANY(permitted_actions)`, action).Scan(&n), action)
		require.GreaterOrEqual(t, n, 1, action)
	}
}

func TestMigration000085_DownRemovesOwnActionsAndTemplates(t *testing.T) {
	ctx := context.Background()
	down, err := os.ReadFile("../../deployments/migrations/000085_register_voting_execution_and_ip_review_policy_actions.down.sql")
	require.NoError(t, err)
	tx, err := ownerPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	var n int
	for action := range votingExecIPActions {
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM permission_definitions WHERE action_name = $1`, action).Scan(&n))
		require.Equal(t, 0, n, action)
	}
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM role_template_versions WHERE published_by = 'migration:000085'`).Scan(&n))
	require.Equal(t, 0, n)
}
