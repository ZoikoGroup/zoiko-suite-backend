//go:build integration

package store_test

// ACC-14 period reperform grants for BNK-05 BR-17h (CTO directive D3): single use, scope, expiry, period revision,
// issuer independence, and the database backstop against raw SQL.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

func grantCtx() (context.Context, string) {
	tenant := uuid.NewString()
	return svcmiddleware.WithTenant(context.Background(), tenant), tenant
}

func grantPeriod(t *testing.T, ctx context.Context, name string) *domain.FiscalPeriod {
	t.Helper()
	return openFiscalPeriod(t, ctx, testStore, name)
}

func issue(t *testing.T, ctx context.Context, periodID, run string) *domain.ReperformGrant {
	t.Helper()
	g, err := testStore.IssueReperformGrant(ctx, periodID, domain.IssueReperformGrantRequest{
		BankAccountID: "acct-1", RunID: run, Reason: "late bank file"}, "close-lead-1", "corr-1", 15*time.Minute)
	require.NoError(t, err)
	return g
}

// forcePeriod sets a period's state directly (fixture only: the state machine's own trigger forbids the jump).
func forcePeriod(t *testing.T, periodID, state, expires string) {
	t.Helper()
	_, err := testPool.Exec(context.Background(), `ALTER TABLE fiscal_periods DISABLE TRIGGER USER;
		UPDATE fiscal_periods SET close_status = '`+state+`', reopen_expires_at = `+expires+`,
		reopened_at = CASE WHEN `+expires+` IS NULL THEN NULL ELSE `+expires+` - interval '1 hour' END WHERE fiscal_period_id = '`+periodID+`';
		ALTER TABLE fiscal_periods ENABLE TRIGGER USER;`)
	require.NoError(t, err)
}

func consumeReq(le, run, request string) domain.ConsumeReperformGrantRequest {
	return domain.ConsumeReperformGrantRequest{RequestID: request, LegalEntityID: le, BankAccountID: "acct-1", RunID: run,
		Action: domain.ReperformGrantAction, RequestedBy: "requester-1", ApprovedBy: "approver-1"}
}

func TestReperformGrant_SingleUseAndIdempotent(t *testing.T) {
	ctx, _ := grantCtx()
	fp := grantPeriod(t, ctx, "grant single use")
	g := issue(t, ctx, fp.FiscalPeriodID, "run-1")
	require.Equal(t, domain.GrantIssued, g.Status)

	first, err := testStore.ConsumeReperformGrant(ctx, g.GrantID, consumeReq("le-1", "run-1", "req-1"), "bankrec-svc", "corr-2")
	require.NoError(t, err)
	require.False(t, first.Replayed)
	require.Equal(t, g.GrantID, first.Reference)

	again, err := testStore.ConsumeReperformGrant(ctx, g.GrantID, consumeReq("le-1", "run-1", "req-1"), "bankrec-svc", "corr-3")
	require.NoError(t, err)
	require.True(t, again.Replayed, "the same request id replays")
	require.Equal(t, first.ConsumedAt, again.ConsumedAt)

	_, err = testStore.ConsumeReperformGrant(ctx, g.GrantID, consumeReq("le-1", "run-1", "req-2"), "bankrec-svc", "corr-4")
	require.ErrorIs(t, err, domain.ErrGrantConsumed, "a different request cannot spend it again")

	_, err = testStore.RevokeReperformGrant(ctx, g.GrantID, "close-lead-1", "x", "corr")
	require.ErrorIs(t, err, domain.ErrGrantConsumed)
}

func TestReperformGrant_ScopeIsEnforced(t *testing.T) {
	ctx, _ := grantCtx()
	fp := grantPeriod(t, ctx, "grant scope")
	g := issue(t, ctx, fp.FiscalPeriodID, "run-1")
	for name, mutate := range map[string]func(*domain.ConsumeReperformGrantRequest){
		"other entity":  func(r *domain.ConsumeReperformGrantRequest) { r.LegalEntityID = "le-2" },
		"other account": func(r *domain.ConsumeReperformGrantRequest) { r.BankAccountID = "acct-9" },
		"other run":     func(r *domain.ConsumeReperformGrantRequest) { r.RunID = "run-9" },
		"other action":  func(r *domain.ConsumeReperformGrantRequest) { r.Action = "SOMETHING_ELSE" },
	} {
		req := consumeReq("le-1", "run-1", "req-"+name)
		mutate(&req)
		_, err := testStore.ConsumeReperformGrant(ctx, g.GrantID, req, "bankrec-svc", "corr")
		require.ErrorIs(t, err, domain.ErrGrantScopeMismatch, name)
	}
	got, err := testStore.GetReperformGrant(ctx, g.GrantID)
	require.NoError(t, err)
	require.Equal(t, domain.GrantIssued, got.Status, "a refused consume spends nothing")

	// Another tenant cannot see or spend it.
	other, _ := grantCtx()
	_, err = testStore.GetReperformGrant(other, g.GrantID)
	require.ErrorIs(t, err, domain.ErrGrantNotFound)
	_, err = testStore.ConsumeReperformGrant(other, g.GrantID, consumeReq("le-1", "run-1", "req"), "bankrec-svc", "corr")
	require.ErrorIs(t, err, domain.ErrGrantNotFound)
}

func TestReperformGrant_IssuerMustBeIndependent(t *testing.T) {
	ctx, _ := grantCtx()
	fp := grantPeriod(t, ctx, "grant independence")
	g := issue(t, ctx, fp.FiscalPeriodID, "run-1")
	for _, who := range []string{"requester", "approver"} {
		req := consumeReq("le-1", "run-1", "req-"+who)
		if who == "requester" {
			req.RequestedBy = "close-lead-1"
		} else {
			req.ApprovedBy = "close-lead-1"
		}
		_, err := testStore.ConsumeReperformGrant(ctx, g.GrantID, req, "bankrec-svc", "corr")
		require.ErrorIs(t, err, domain.ErrGrantIssuerNotIndependent, who)
	}
}

func TestReperformGrant_IssueRulesAndLifecycle(t *testing.T) {
	ctx, _ := grantCtx()
	fp := grantPeriod(t, ctx, "grant issue rules")
	g := issue(t, ctx, fp.FiscalPeriodID, "run-1")

	_, err := testStore.IssueReperformGrant(ctx, fp.FiscalPeriodID, domain.IssueReperformGrantRequest{
		BankAccountID: "acct-1", RunID: "run-1", Reason: "again"}, "close-lead-1", "corr", time.Minute)
	require.ErrorIs(t, err, domain.ErrGrantAlreadyIssued)
	_, err = testStore.IssueReperformGrant(ctx, fp.FiscalPeriodID, domain.IssueReperformGrantRequest{
		BankAccountID: "acct-1", RunID: "run-2", Reason: "x"}, "close-lead-1", "corr", 2*time.Hour)
	require.ErrorIs(t, err, domain.ErrGrantTTLInvalid)

	// Revoke, then a revoked grant cannot be consumed, and a new one can be issued.
	_, err = testStore.RevokeReperformGrant(ctx, g.GrantID, "close-lead-1", "wrong run", "corr")
	require.NoError(t, err)
	_, err = testStore.ConsumeReperformGrant(ctx, g.GrantID, consumeReq("le-1", "run-1", "req-1"), "bankrec-svc", "corr")
	require.ErrorIs(t, err, domain.ErrGrantRevoked)
	issue(t, ctx, fp.FiscalPeriodID, "run-1")

	// A period that no longer accepts ordinary activity issues nothing.
	forcePeriod(t, fp.FiscalPeriodID, "CLOSE_REVIEW", "NULL::timestamptz")
	_, err = testStore.IssueReperformGrant(ctx, fp.FiscalPeriodID, domain.IssueReperformGrantRequest{
		BankAccountID: "acct-1", RunID: "run-3", Reason: "x"}, "close-lead-1", "corr", time.Minute)
	require.ErrorIs(t, err, domain.ErrGrantNotIssuable)
}

func TestReperformGrant_ExpiryAndPeriodChange(t *testing.T) {
	ctx, tenant := grantCtx()
	fp := grantPeriod(t, ctx, "grant expiry")

	// Expired grant: refused, and a fresh grant for the run can be issued (the expired one is retired).
	g := issue(t, ctx, fp.FiscalPeriodID, "run-1")
	_, err := testPool.Exec(context.Background(), `ALTER TABLE period_reperform_grants DISABLE TRIGGER trg_guard_period_reperform_grant;
		UPDATE period_reperform_grants SET issued_at = now() - interval '20 minutes', expires_at = now() - interval '5 minutes'
		WHERE grant_id = '`+g.GrantID+`';
		ALTER TABLE period_reperform_grants ENABLE TRIGGER trg_guard_period_reperform_grant;`)
	require.NoError(t, err)
	_, err = testStore.ConsumeReperformGrant(ctx, g.GrantID, consumeReq("le-1", "run-1", "req-1"), "bankrec-svc", "corr")
	require.ErrorIs(t, err, domain.ErrGrantExpired)
	fresh := issue(t, ctx, fp.FiscalPeriodID, "run-1")
	require.NotEqual(t, g.GrantID, fresh.GrantID)

	// The period's revision moves (a transition row), the state still allows activity: the grant is dead anyway.
	_, err = testPool.Exec(context.Background(), `INSERT INTO period_state_transitions (transition_id, tenant_id, fiscal_period_id,
		from_state, to_state, principal_id, reason, occurred_at) VALUES (gen_random_uuid(), $1, $2, 'OPEN', 'OPEN', 'p', 'test', now())`,
		tenant, fp.FiscalPeriodID)
	require.NoError(t, err)
	_, err = testStore.ConsumeReperformGrant(ctx, fresh.GrantID, consumeReq("le-1", "run-1", "req-2"), "bankrec-svc", "corr")
	require.ErrorIs(t, err, domain.ErrGrantPeriodChanged)
}

// A reopen window that lapses writes no transition row, so only the state check can catch it (revision unchanged).
func TestReperformGrant_LapsedReopenWindowRefuses(t *testing.T) {
	ctx, _ := grantCtx()
	fp := grantPeriod(t, ctx, "grant lapsed window")
	g := issue(t, ctx, fp.FiscalPeriodID, "run-1")
	forcePeriod(t, fp.FiscalPeriodID, "AUTHORIZED_REOPEN", "(now() - interval '1 minute')")
	_, err := testStore.ConsumeReperformGrant(ctx, g.GrantID, consumeReq("le-1", "run-1", "req-1"), "bankrec-svc", "corr")
	require.ErrorIs(t, err, domain.ErrGrantPeriodChanged)

	// Inside an approved window the grant is spendable.
	forcePeriod(t, fp.FiscalPeriodID, "AUTHORIZED_REOPEN", "(now() + interval '1 hour')")
	_, err = testStore.ConsumeReperformGrant(ctx, g.GrantID, consumeReq("le-1", "run-1", "req-2"), "bankrec-svc", "corr")
	require.NoError(t, err)
}

func TestReperformGrant_DatabaseBackstop(t *testing.T) {
	ctx, tenant := grantCtx()
	fp := grantPeriod(t, ctx, "grant backstop")
	g := issue(t, ctx, fp.FiscalPeriodID, "run-1")
	exec := func(sql string, args ...any) error {
		_, err := testPool.Exec(context.Background(), sql, args...)
		return err
	}

	require.Error(t, exec(`DELETE FROM period_reperform_grants WHERE grant_id = $1`, g.GrantID), "never deleted")
	require.Error(t, exec(`UPDATE period_reperform_grants SET run_id = 'run-9' WHERE grant_id = $1`, g.GrantID), "scope immutable")
	require.Error(t, exec(`UPDATE period_reperform_grants SET expires_at = expires_at + interval '10 minutes' WHERE grant_id = $1`, g.GrantID),
		"expiry cannot be extended")
	require.Error(t, exec(`INSERT INTO period_reperform_grants (tenant_id, legal_entity_id, fiscal_period_id, bank_account_id, run_id,
		period_revision, reason, issued_by, expires_at) VALUES ($1, 'le-1', $2, 'a', 'run-7', 999, 'x', 'p', now() + interval '5 minutes')`,
		tenant, fp.FiscalPeriodID), "a grant must carry the period's current revision")
	require.Error(t, exec(`INSERT INTO period_reperform_grants (tenant_id, legal_entity_id, fiscal_period_id, bank_account_id, run_id,
		period_revision, reason, issued_by, expires_at) VALUES ($1, 'le-1', $2, 'a', 'run-8', 0, 'x', 'p', now() + interval '3 hours')`,
		tenant, fp.FiscalPeriodID), "ttl is capped at an hour")

	// Raw SQL cannot spend a grant after the period moved, even bypassing the service.
	_, err := testPool.Exec(context.Background(), `INSERT INTO period_state_transitions (transition_id, tenant_id, fiscal_period_id,
		from_state, to_state, principal_id, reason, occurred_at) VALUES (gen_random_uuid(), $1, $2, 'OPEN', 'OPEN', 'p', 'test', now())`,
		tenant, fp.FiscalPeriodID)
	require.NoError(t, err)
	require.Error(t, exec(`UPDATE period_reperform_grants SET status='CONSUMED', consumed_by='x', consumed_at=now(),
		consume_request_id='r' WHERE grant_id = $1`, g.GrantID))
}

func TestReperformGrantMigration_RollbackKeepsDataAndReapplies(t *testing.T) {
	base := filepath.Join("..", "..", "deployments", "migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(base, n))
		require.NoError(t, err)
		return string(b)
	}
	up, down := read("000027_period_reperform_grants.up.sql"), read("000027_period_reperform_grants.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(context.Background(), up) })

	ctx, _ := grantCtx()
	fp := grantPeriod(t, ctx, "grant rollback")
	g := issue(t, ctx, fp.FiscalPeriodID, "run-1")

	triggers := func() (n int) {
		require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM pg_trigger WHERE tgname = 'trg_guard_period_reperform_grant'`).Scan(&n))
		return
	}
	require.Equal(t, 1, triggers())
	_, err := testPool.Exec(context.Background(), down)
	require.NoError(t, err)
	require.Zero(t, triggers())
	var n int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM period_reperform_grants WHERE grant_id = $1`, g.GrantID).Scan(&n))
	require.Equal(t, 1, n, "rollback deletes nothing")
	_, err = testPool.Exec(context.Background(), up)
	require.NoError(t, err)
	_, err = testPool.Exec(context.Background(), up)
	require.NoError(t, err, "re-runnable")
	require.Equal(t, 1, triggers())
	require.False(t, errors.Is(err, context.Canceled))
}
