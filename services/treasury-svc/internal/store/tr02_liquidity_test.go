//go:build integration

package store_test

// Tracker TR-02 (A27) against real Postgres. BNK-09: "Insufficient/uncertain
// liquidity … blocks completion." A transfer's amount is decided against the
// source account's latest balance, the account's other transfers in flight
// and the entity's minimum, in the transaction that puts it in flight.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// fundAccount records a balance for an account, as an accepted bank
// statement would (TR-01).
func fundAccount(t *testing.T, ctx context.Context, tenantID, bankAccountID string, available domain.Decimal, asOf time.Time) {
	t.Helper()
	if err := testStore.CreateCashBalance(ctx, &domain.CashBalance{
		BalanceID: uuid.New().String(), TenantID: tenantID, BankAccountID: bankAccountID,
		LedgerBalance: available, AvailableBalance: available, AsOfTimestamp: asOf, CorrelationID: "stmt-" + uuid.New().String(),
	}); err != nil {
		t.Fatalf("fund account: %v", err)
	}
	// TR-09: an account's cash funds nothing until its restrictions are
	// attested. These fixtures are not about restrictions: attest none.
	attestAccount(t, tenantID, bankAccountID)
}

type tr02Fixture struct {
	ctx           context.Context
	tenantID      string
	src, tgt      string
	legalEntityID string
	n             int
}

// newTR02Fixture: two USD accounts of one tenant; the source holds
// `available` as of an hour ago (fresh, TR-03), unless available is "".
func newTR02Fixture(t *testing.T, available domain.Decimal) *tr02Fixture {
	t.Helper()
	cleanTables(t)
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	src := newTestAccount(tenantID, uuid.New().String())
	tgt := newTestAccount(tenantID, src.LegalEntityID)
	for _, a := range []*domain.BankAccount{src, tgt} {
		if _, err := createBankAccount(t, testStore, ctx, a); err != nil {
			t.Fatalf("create account: %v", err)
		}
	}
	if available != "" {
		fundAccount(t, ctx, tenantID, src.BankAccountID, available, time.Now().UTC().Add(-time.Hour))
	}
	return &tr02Fixture{ctx: ctx, tenantID: tenantID, src: src.BankAccountID, tgt: tgt.BankAccountID, legalEntityID: src.LegalEntityID}
}

func (f *tr02Fixture) create(amount domain.Decimal, draft bool) (*domain.TreasuryTransfer, error) {
	f.n++
	tr, _, err := testStore.CreateTreasuryTransfer(f.ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: f.tenantID, SourceBankAccountID: f.src, TargetBankAccountID: f.tgt,
		Amount: amount, CurrencyCode: "USD", CorrelationID: fmt.Sprintf("tr02-%d", f.n), MakerPrincipalID: "maker-1", SaveAsDraft: draft,
	})
	return tr, err
}

func (f *tr02Fixture) transferCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM treasury_transfers WHERE tenant_id=$1`, f.tenantID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func mustRefuse(t *testing.T, err, want error, what string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: err = %v, want %v", what, err, want)
	}
}

// With no balance on file the account's cash is unknown: a transfer for
// approval is refused and nothing is written. A draft reserves nothing and
// is accepted; submitting it is refused and it stays a draft.
func TestTR02_NoBalanceOnFileIsUncertainLiquidity(t *testing.T) {
	f := newTR02Fixture(t, "")
	_, err := f.create("10", false)
	mustRefuse(t, err, domain.ErrLiquidityUncertain, "create with no balance")
	if n := f.transferCount(t); n != 0 {
		t.Fatalf("a refused create wrote %d transfers", n)
	}

	draft, err := f.create("10", true)
	if err != nil {
		t.Fatalf("a draft needs no liquidity: %v", err)
	}
	_, err = testStore.SubmitTransferForApproval(f.ctx, domain.SubmitTransferForApprovalParams{TenantID: f.tenantID, TransferID: draft.TransferID, ActorPrincipalID: "maker-1"})
	mustRefuse(t, err, domain.ErrLiquidityUncertain, "submit with no balance")
	got, err := testStore.GetTreasuryTransfer(f.ctx, f.tenantID, draft.TransferID)
	if err != nil || got.Status != domain.TransferDraft {
		t.Fatalf("refused submit left status %v (err %v), want DRAFT", got, err)
	}
}

// A transfer not in the source account's currency has no FX leg to pay it
// from: its liquidity cannot be established.
func TestTR02_ATransferNotInTheAccountsCurrencyIsUncertain(t *testing.T) {
	f := newTR02Fixture(t, "1000")
	_, _, err := testStore.CreateTreasuryTransfer(f.ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: f.tenantID, SourceBankAccountID: f.src, TargetBankAccountID: f.tgt,
		Amount: "10", CurrencyCode: "EUR", CorrelationID: "tr02-eur", MakerPrincipalID: "maker-1",
	})
	mustRefuse(t, err, domain.ErrLiquidityUncertain, "EUR from a USD account")
	if _, _, err := testStore.CreateTreasuryTransfer(f.ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: f.tenantID, SourceBankAccountID: f.src, TargetBankAccountID: f.tgt,
		Amount: "10", CurrencyCode: "usd", CorrelationID: "tr02-usd-lower", MakerPrincipalID: "maker-1",
	}); err != nil {
		t.Fatalf("the account's currency in another case is the same currency: %v", err)
	}
}

// The balance covers transfers in flight and this one, to the cent, and no
// more. A cancelled transfer releases what it reserved.
func TestTR02_TransfersInFlightAreReservedAgainstTheBalance(t *testing.T) {
	f := newTR02Fixture(t, "100.00")
	first, err := f.create("60.00", false)
	if err != nil {
		t.Fatalf("60 of 100: %v", err)
	}
	_, err = f.create("40.01", false)
	mustRefuse(t, err, domain.ErrInsufficientLiquidity, "40.01 with 60 in flight")
	if _, err := f.create("40.00", false); err != nil {
		t.Fatalf("exactly the rest: %v", err)
	}
	_, err = f.create("0.01", false)
	mustRefuse(t, err, domain.ErrInsufficientLiquidity, "a cent more than the balance")

	if _, err := testStore.CancelBeforeSubmission(f.ctx, domain.CancelBeforeSubmissionParams{TenantID: f.tenantID, TransferID: first.TransferID, Reason: "x", ActorPrincipalID: "maker-1"}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := f.create("60.00", false); err != nil {
		t.Fatalf("a cancelled transfer still reserves: %v", err)
	}
}

// Every in-flight state reserves; a completed transfer reserves only while
// the balance on file is older than it.
func TestTR02_WhatReservesAndWhatDoesNot(t *testing.T) {
	f := newTR02Fixture(t, "100")
	insert := func(status string, updatedAt time.Time) {
		t.Helper()
		f.n++
		var settledAt *time.Time // TR-05: COMPLETED only when settled; T8: the ledger steps too
		if status == domain.TransferCompleted || status == domain.TransferLedgerPosted || status == domain.TransferIntercompanyPaired {
			settledAt = &updatedAt
		}
		if _, err := testPool.Exec(context.Background(), `
			INSERT INTO treasury_transfers (tenant_id, source_bank_account_id, target_bank_account_id, amount, currency_code,
			    correlation_id, is_cross_entity, protected_field_hash, status, maker_principal_id, updated_at, settled_at)
			VALUES ($1,$2,$3,10,'USD',$4,false,'h',$5,'maker-1',$6,$7)`,
			f.tenantID, f.src, f.tgt, fmt.Sprintf("seed-%d", f.n), status, updatedAt, settledAt); err != nil {
			t.Fatalf("seed %s: %v", status, err)
		}
	}
	now := time.Now().UTC()
	for _, s := range []string{"PENDING_APPROVAL", "APPROVED", "AUTHORIZED", "SUBMITTED", "LEDGER_POSTED", "INTERCOMPANY_PAIRED"} {
		insert(s, now)
	}
	insert(domain.TransferCompleted, now)                    // after the balance's as-of: reserves
	insert(domain.TransferCompleted, now.Add(-48*time.Hour)) // before it: the balance shows it
	for _, s := range []string{"DRAFT", "REJECTED", "CANCELLED", "RETURNED"} {
		insert(s, now)
	}
	// 7 × 10 reserved of 100: 30 is left.
	_, err := f.create("30.01", false)
	mustRefuse(t, err, domain.ErrInsufficientLiquidity, "30.01 with 70 reserved")
	if _, err := f.create("30", false); err != nil {
		t.Fatalf("30 with 70 reserved: %v", err)
	}

	// A newer balance that already shows the completed transfer releases it.
	// It is dated by the database clock, after the completed transfer and
	// not in the future (a future-dated balance is never eligible, T7).
	fundAccount(t, f.ctx, f.tenantID, f.src, "100", dbNow(t))
	if _, err := f.create("10", false); err != nil {
		t.Fatalf("the newer balance shows the completed transfer: %v", err)
	}
}

// The entity's minimum for the currency must remain after the transfer.
func TestTR02_TheMinimumBalanceMustRemain(t *testing.T) {
	f := newTR02Fixture(t, "100")
	if err := testStore.SetLiquidityThreshold(f.ctx, &domain.LiquidityThreshold{
		ThresholdID: uuid.New().String(), TenantID: f.tenantID, LegalEntityID: f.legalEntityID, CurrencyCode: "USD", MinimumRequiredBalance: "30",
	}); err != nil {
		t.Fatalf("threshold: %v", err)
	}
	_, err := f.create("70.01", false)
	mustRefuse(t, err, domain.ErrMinimumBalanceBreach, "leaves 29.99 of a 30 minimum")
	if _, err := f.create("70", false); err != nil {
		t.Fatalf("leaves exactly the minimum: %v", err)
	}
}

// A retried create of an accepted transfer returns it, even though the
// account has nothing left: its reservation is its own.
func TestTR02_ARetriedCreateIsNotCountedTwice(t *testing.T) {
	f := newTR02Fixture(t, "100")
	p := domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: f.tenantID, SourceBankAccountID: f.src, TargetBankAccountID: f.tgt,
		Amount: "100", CurrencyCode: "USD", CorrelationID: "tr02-retry", MakerPrincipalID: "maker-1",
	}
	first, created, err := testStore.CreateTreasuryTransfer(f.ctx, p)
	if err != nil || !created {
		t.Fatalf("first: created=%v err=%v", created, err)
	}
	again, created, err := testStore.CreateTreasuryTransfer(f.ctx, p)
	if err != nil || created || again.TransferID != first.TransferID {
		t.Fatalf("retry: created=%v err=%v id=%v, want the original", created, err, again)
	}
}

// A returned transfer reserves nothing; resubmitting it decides its
// liquidity again, against what is in flight now.
func TestTR02_AResubmittedTransferIsCheckedAgain(t *testing.T) {
	f := newTR02Fixture(t, "100")
	tr, err := f.create("80", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := approveTyped(f.ctx, domain.ApproveTreasuryTransferParams{TenantID: f.tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := testStore.MarkTransferSubmitted(f.ctx, f.tenantID, tr.TransferID, "attempt-1", "executor-1", storeTestRail); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, err := testStore.MarkTransferReturned(f.ctx, domain.MarkTransferReturnedParams{TenantID: f.tenantID, TransferID: tr.TransferID, Reason: "closed account", ActorPrincipalID: "ops-1"}); err != nil {
		t.Fatalf("return: %v", err)
	}
	if _, err := f.create("50", false); err != nil {
		t.Fatalf("a returned transfer still reserves: %v", err)
	}
	_, err = testStore.ResolveTreasuryTransfer(f.ctx, domain.ResolveTreasuryTransferParams{TenantID: f.tenantID, TransferID: tr.TransferID, Resolution: domain.ResolutionResubmit, ActorPrincipalID: "ops-1"})
	mustRefuse(t, err, domain.ErrInsufficientLiquidity, "resubmit 80 with 50 in flight")
	got, _ := testStore.GetTreasuryTransfer(f.ctx, f.tenantID, tr.TransferID)
	if got.Status != domain.TransferReturned {
		t.Fatalf("refused resubmit left status %s, want RETURNED", got.Status)
	}
}

// Before the payment leaves, the transfer is checked again: its own
// amount once, against the balance on file now.
func TestTR02_TheCheckBeforeExecutionCountsTheTransferOnce(t *testing.T) {
	f := newTR02Fixture(t, "100")
	tr, err := f.create("100", false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := testStore.CheckTransferLiquidity(f.ctx, f.tenantID, tr.TransferID); err != nil {
		t.Fatalf("the transfer is covered and counted once: %v", err)
	}
	fundAccount(t, f.ctx, f.tenantID, f.src, "99.99", time.Now().UTC())
	mustRefuse(t, testStore.CheckTransferLiquidity(f.ctx, f.tenantID, tr.TransferID), domain.ErrInsufficientLiquidity, "a newer, lower balance")
	mustRefuse(t, testStore.CheckTransferLiquidity(f.ctx, f.tenantID, uuid.New().String()), domain.ErrTransferNotFound, "unknown transfer")
}

// Two transfers from one account, each covered alone but not together,
// created at the same moment: exactly one is accepted. Both are held at
// their INSERT (a SHARE lock on the table) until both have made their
// liquidity decision or are waiting to; without the account's liquidity
// lock both would decide on the same cash and both would be written.
func TestTR02_ConcurrentTransfersCannotSpendTheSameCash(t *testing.T) {
	f := newTR02Fixture(t, "100")
	ctx := context.Background()

	gate, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer gate.Rollback(ctx)
	if _, err := gate.Exec(ctx, `LOCK TABLE treasury_transfers IN SHARE MODE`); err != nil {
		t.Fatalf("lock: %v", err)
	}

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, errs[i] = testStore.CreateTreasuryTransfer(f.ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
				ValueDate: tr15ValueDate, Purpose: tr15Purpose,
				TenantID: f.tenantID, SourceBankAccountID: f.src, TargetBankAccountID: f.tgt,
				Amount: "60", CurrencyCode: "USD", CorrelationID: fmt.Sprintf("tr02-race-%d", i), MakerPrincipalID: "maker-1",
			})
		}(i)
	}

	// Wait until both creates are blocked on a lock: one at its INSERT,
	// the other at the account's liquidity lock (or, without it, at its
	// INSERT too).
	deadline := time.Now().Add(20 * time.Second)
	for {
		var waiting int
		if err := testPool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND datname = current_database()`).Scan(&waiting); err != nil {
			t.Fatalf("pg_stat_activity: %v", err)
		}
		if waiting >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the two creates never both waited (waiting=%d)", waiting)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := gate.Rollback(ctx); err != nil {
		t.Fatalf("release: %v", err)
	}
	wg.Wait()

	var ok, refused int
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, domain.ErrInsufficientLiquidity):
			refused++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || refused != 1 {
		t.Fatalf("accepted %d, refused %d: want exactly one of two 60s from 100", ok, refused)
	}
	if n := f.transferCount(t); n != 1 {
		t.Fatalf("%d transfers written, want 1", n)
	}
}
