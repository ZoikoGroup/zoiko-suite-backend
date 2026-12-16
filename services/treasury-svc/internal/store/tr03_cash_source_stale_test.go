//go:build integration

package store_test

// Tracker TR-03 (A17) against real Postgres. ZS-SVC-E-001 BNK-08: a stale
// source "may block treasury decisions by policy; never silently carry
// forward old bank balance as current"; BNK-09: "uncertain liquidity …
// blocks completion"; ZS-SVC-SPEC-001 SVC-NEG-14: a "critical command never
// relies on stale projection as authority". A transfer is decided only on a
// balance no older than BNK-08's own freshness threshold.

import (
	"context"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// dbNow is the database clock the check measures age against.
func dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := testPool.QueryRow(context.Background(), `SELECT now()`).Scan(&now); err != nil {
		t.Fatalf("now: %v", err)
	}
	return now
}

// A balance a minute past the threshold is stale; a minute inside it is
// not. Stale wins over the amount: even a covered transfer is refused, and
// nothing is written.
func TestTR03_ABalanceOlderThanTheThresholdBlocksATransfer(t *testing.T) {
	f := newTR02Fixture(t, "")
	threshold := domain.BankBalanceStalenessThreshold
	fundAccount(t, f.ctx, f.tenantID, f.src, "1000", dbNow(t).Add(-threshold-time.Minute))

	_, err := f.create("10", false)
	mustRefuse(t, err, domain.ErrCashSourceStale, "a balance past the threshold")
	if n := f.transferCount(t); n != 0 {
		t.Fatalf("a refused create wrote %d transfers", n)
	}

	// A newer statement inside the threshold is the account's cash again.
	fundAccount(t, f.ctx, f.tenantID, f.src, "1000", dbNow(t).Add(-threshold+time.Minute))
	if _, err := f.create("10", false); err != nil {
		t.Fatalf("a balance inside the threshold: %v", err)
	}
}

// The latest balance decides. An older, stale balance does not block once
// a fresh one is on file, and a fresh balance does not hide that the latest
// one is stale — there is no fallback to an earlier figure.
func TestTR03_OnlyTheLatestBalanceCounts(t *testing.T) {
	f := newTR02Fixture(t, "") // no balance yet
	now := dbNow(t)
	threshold := domain.BankBalanceStalenessThreshold
	fundAccount(t, f.ctx, f.tenantID, f.src, "1000", now.Add(-3*threshold))
	fundAccount(t, f.ctx, f.tenantID, f.src, "1000", now.Add(-time.Hour))
	if _, err := f.create("10", false); err != nil {
		t.Fatalf("the latest balance is fresh: %v", err)
	}

	g := newTR02Fixture(t, "")
	now = dbNow(t)
	fundAccount(t, g.ctx, g.tenantID, g.src, "1000", now.Add(-threshold-time.Hour))
	_, err := g.create("10", false)
	mustRefuse(t, err, domain.ErrCashSourceStale, "only a stale balance on file")
}

// A draft reserves nothing and may be saved on a stale balance; every
// step that puts the amount in flight, and the check before the payment
// leaves, refuses while the balance is stale.
func TestTR03_EveryStepThatCommitsCashRefusesAStaleBalance(t *testing.T) {
	f := newTR02Fixture(t, "1000") // fresh
	approved, err := f.create("100", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := testStore.ApproveTreasuryTransfer(f.ctx, domain.ApproveTreasuryTransferParams{TenantID: f.tenantID, TransferID: approved.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	returned, err := f.create("100", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := testStore.ApproveTreasuryTransfer(f.ctx, domain.ApproveTreasuryTransferParams{TenantID: f.tenantID, TransferID: returned.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := testStore.MarkTransferSubmitted(f.ctx, f.tenantID, returned.TransferID, "attempt-1"); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, err := testStore.MarkTransferReturned(f.ctx, domain.MarkTransferReturnedParams{TenantID: f.tenantID, TransferID: returned.TransferID, Reason: "x", ActorPrincipalID: "ops-1"}); err != nil {
		t.Fatalf("return: %v", err)
	}

	// Time passes: the balance on file ages past the threshold. Age it in
	// place rather than sleep (test-only; cash_balances has no mutation
	// trigger).
	if _, err := testPool.Exec(context.Background(), `UPDATE cash_balances SET as_of_timestamp = as_of_timestamp - $2::interval WHERE tenant_id = $1`,
		f.tenantID, "48 hours"); err != nil {
		t.Fatalf("age the balance: %v", err)
	}

	draft, err := f.create("10", true)
	if err != nil {
		t.Fatalf("a draft reserves nothing: %v", err)
	}
	_, err = testStore.SubmitTransferForApproval(f.ctx, domain.SubmitTransferForApprovalParams{TenantID: f.tenantID, TransferID: draft.TransferID, ActorPrincipalID: "maker-1"})
	mustRefuse(t, err, domain.ErrCashSourceStale, "submit for approval")
	_, err = f.create("10", false)
	mustRefuse(t, err, domain.ErrCashSourceStale, "create for approval")
	_, err = testStore.ResolveTreasuryTransfer(f.ctx, domain.ResolveTreasuryTransferParams{TenantID: f.tenantID, TransferID: returned.TransferID, Resolution: domain.ResolutionResubmit, ActorPrincipalID: "ops-1"})
	mustRefuse(t, err, domain.ErrCashSourceStale, "resubmit")
	mustRefuse(t, testStore.CheckTransferLiquidity(f.ctx, f.tenantID, approved.TransferID), domain.ErrCashSourceStale, "the check before execution")

	for id, want := range map[string]string{draft.TransferID: domain.TransferDraft, returned.TransferID: domain.TransferReturned, approved.TransferID: domain.TransferApproved} {
		got, err := testStore.GetTreasuryTransfer(f.ctx, f.tenantID, id)
		if err != nil || got.Status != want {
			t.Fatalf("transfer %s: status %v (err %v), want %s", id, got, err, want)
		}
	}
}
