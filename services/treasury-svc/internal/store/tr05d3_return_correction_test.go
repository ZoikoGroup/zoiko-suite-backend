//go:build integration

package store_test

// Tracker TR-05d3 (CTO directive ZS-FIN-CTO-003 Q8-Q11; migration 000035): a verified return's fee breakdown (gross =
// net + fee, recorded by one person and verified by another) and the record of its correction (every attempt, the
// journal and intercompany correction recorded once, RECONCILED only with them). The general-ledger and intercompany
// calls are the handler's (internal/handler/tr05d3_return_correction_test.go); here, what is recorded and what the
// database refuses.

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

// tr05d3Raw runs statements as the superuser with the triggers off: only to shape a fixture.
func tr05d3Raw(t *testing.T, stmts ...string) {
	t.Helper()
	bg := context.Background()
	tx, err := testPool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(bg) //nolint:errcheck // committed below
	for _, q := range append([]string{`SET LOCAL session_replication_role = replica`}, stmts...) {
		if _, err := tx.Exec(bg, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(bg); err != nil {
		t.Fatal(err)
	}
}

// tr05d3Verified is a COMPLETED 100 USD transfer whose return of 40 is verified; with a breakdown (net, fee, bearer)
// recorded with the evidence by ops-1 and verified with it by checker-2, or without one (net ""). crossEntity gives the
// transfer the journal and intercompany pair a cross-entity execution records.
func tr05d3Verified(t *testing.T, crossEntity bool, net, fee, bearer string) (*tr05, *domain.TreasuryTransfer, *domain.TransferReturn) {
	t.Helper()
	x, tr, r := tr05eReturned(t)
	if crossEntity {
		tr05d3Raw(t, `UPDATE treasury_transfers SET is_cross_entity = true, source_journal_id = 'j-orig', intercompany_entry_id = 'ic-1'
			WHERE transfer_id = '`+tr.TransferID+`'`)
		tr = x.get(tr.TransferID)
	}
	p := domain.RecordReturnEvidenceParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID, ReturnedAmount: "40",
		CurrencyCode: "USD", ValueDate: time.Now().UTC().Format("2006-01-02"), EvidenceRef: "stmt-line-7", Reason: "beneficiary account closed",
		ActorPrincipalID: "ops-1"}
	if net != "" {
		p.Breakdown = &domain.ReturnBreakdown{NetCreditedAmount: domain.Decimal(net), FeeWithheldAmount: domain.Decimal(fee), FeeBearer: bearer}
	}
	ev, err := testStore.RecordReturnEvidence(x.ctx, p)
	if err != nil {
		t.Fatalf("fixture evidence: %v", err)
	}
	v, err := tr05eVerify(x, tr, ev, ev.EvidenceVersion, "checker-2")
	if err != nil {
		t.Fatalf("fixture verify: %v", err)
	}
	return x, tr, v
}

func tr05d3Outcome(x *tr05, tr *domain.TreasuryTransfer, r *domain.TransferReturn, journal, ic, reason string) (*domain.TransferReturn, error) {
	return testStore.RecordReturnCorrectionOutcome(x.ctx, domain.ReturnCorrectionOutcome{TenantID: x.tenantID, TransferID: tr.TransferID,
		ReturnID: r.ReturnID, ActorPrincipalID: "controller-1", CorrectionJournalID: journal, IntercompanyCorrectionID: ic,
		PendingReason: reason, PendingDetail: map[bool]string{true: "", false: "because " + reason}[reason == ""]})
}

// A breakdown given with the evidence is recorded with it, and verified with it by the evidence's verifier.
func TestTR05d3_TheBreakdownTravelsWithTheEvidence(t *testing.T) {
	x, tr, r := tr05d3Verified(t, false, "39.00", "1", "payer")
	if r.NetCreditedAmount != "39" || r.FeeWithheldAmount != "1" || r.FeeBearer != domain.FeeBearerPayer || r.BreakdownEvidenceRef != "stmt-line-7" ||
		r.BreakdownRecordedBy != "ops-1" || r.BreakdownVerifiedBy == nil || *r.BreakdownVerifiedBy != "checker-2" || r.BreakdownVersion != 1 {
		t.Fatalf("return %+v", r)
	}
	if tr05eEvents(t, r.ReturnID, "evidence-recorded") != 1 || tr05eEvents(t, r.ReturnID, "verified") != 1 {
		t.Fatal("events")
	}
	// Recorded again before verification without a breakdown: the earlier one described evidence now replaced.
	x2, tr2, r2 := tr05eReturned(t)
	p := domain.RecordReturnEvidenceParams{TenantID: x2.tenantID, TransferID: tr2.TransferID, ReturnID: r2.ReturnID, ReturnedAmount: "40",
		CurrencyCode: "USD", ValueDate: time.Now().UTC().Format("2006-01-02"), EvidenceRef: "s", Reason: "r", ActorPrincipalID: "ops-1",
		Breakdown: &domain.ReturnBreakdown{NetCreditedAmount: "40", FeeWithheldAmount: "0"}}
	if got, err := testStore.RecordReturnEvidence(x2.ctx, p); err != nil || got.NetCreditedAmount != "40" || got.FeeWithheldAmount != "0" || got.BreakdownVersion != 1 {
		t.Fatalf("with breakdown: %+v %v", got, err)
	}
	p.Breakdown = nil
	got, err := testStore.RecordReturnEvidence(x2.ctx, p)
	if err != nil || got.NetCreditedAmount != "" || got.FeeWithheldAmount != "" || got.BreakdownVersion != 2 || got.EvidenceVersion != 2 {
		t.Fatalf("replaced without: %+v %v", got, err)
	}
	if v, err := tr05eVerify(x2, tr2, got, 2, "checker-2"); err != nil || v.BreakdownVerifiedBy != nil {
		t.Fatalf("verified without a breakdown: %+v %v", v, err)
	}
	// A breakdown that does not add up, or that infers a fee, is refused with the evidence.
	x3, tr3, r3 := tr05eReturned(t)
	for name, tc := range map[string]struct {
		b    domain.ReturnBreakdown
		want error
	}{
		"net + fee short":   {domain.ReturnBreakdown{NetCreditedAmount: "39", FeeWithheldAmount: "0.5", FeeBearer: "PAYER"}, domain.ErrReturnBreakdownMismatch},
		"fee unstated":      {domain.ReturnBreakdown{NetCreditedAmount: "39"}, domain.ErrInvalidReturnBreakdown},
		"fee without payer": {domain.ReturnBreakdown{NetCreditedAmount: "39", FeeWithheldAmount: "1"}, domain.ErrInvalidReturnBreakdown},
	} {
		p := domain.RecordReturnEvidenceParams{TenantID: x3.tenantID, TransferID: tr3.TransferID, ReturnID: r3.ReturnID, ReturnedAmount: "40",
			CurrencyCode: "USD", ValueDate: time.Now().UTC().Format("2006-01-02"), EvidenceRef: "s", Reason: "r", ActorPrincipalID: "ops-1", Breakdown: &tc.b}
		if _, err := testStore.RecordReturnEvidence(x3.ctx, p); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if list, _ := testStore.ListTransferReturns(x3.ctx, x3.tenantID, tr3.TransferID); list.Returns[0].EvidenceVersion != 0 {
		t.Fatal("a refused breakdown recorded the evidence")
	}
	// Evidence with no breakdown, never one before: the breakdown version stays 0.
	_, _, r4 := tr05d3Verified(t, false, "", "", "")
	if r4.BreakdownVersion != 0 || r4.EvidenceVersion != 1 {
		t.Fatalf("no breakdown ever: %+v", r4)
	}
	_ = x
	_ = tr
}

// A return verified without a breakdown (before migration 000035) gets one afterwards: one person records it, another
// verifies the version they read; once verified it never changes.
func TestTR05d3_ALegacyReturnIsSupplementedByTwoPeople(t *testing.T) {
	x, tr, r := tr05d3Verified(t, false, "", "", "")
	rec := func(net, fee, bearer, by string) (*domain.TransferReturn, error) {
		return testStore.RecordReturnBreakdown(x.ctx, domain.RecordReturnBreakdownParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
			Breakdown:        domain.ReturnBreakdown{NetCreditedAmount: domain.Decimal(net), FeeWithheldAmount: domain.Decimal(fee), FeeBearer: bearer, EvidenceRef: "advice-9"},
			ActorPrincipalID: by})
	}
	ver := func(version int, by string) (*domain.TransferReturn, error) {
		return testStore.VerifyReturnBreakdown(x.ctx, domain.VerifyReturnBreakdownParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
			BreakdownVersion: version, ActorPrincipalID: by})
	}
	if _, err := ver(0, "checker-3"); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("verify with nothing recorded: %v", err)
	}
	if _, err := rec("39", "2", "PAYER", "ops-2"); !errors.Is(err, domain.ErrReturnBreakdownMismatch) {
		t.Fatalf("does not add up to the verified 40: %v", err)
	}
	b1, err := rec("38", "2", "RECEIVER", "ops-2")
	if err != nil || b1.BreakdownVersion != 1 || b1.BreakdownEvidenceRef != "advice-9" || b1.Status != domain.ReturnVerified {
		t.Fatalf("record: %+v %v", b1, err)
	}
	b2, err := rec("39", "1", "PAYER", "ops-2")
	if err != nil || b2.BreakdownVersion != 2 {
		t.Fatalf("record again: %+v %v", b2, err)
	}
	if _, err := ver(1, "checker-3"); !errors.Is(err, domain.ErrReturnBreakdownChanged) {
		t.Fatalf("stale version: %v", err)
	}
	if _, err := ver(2, "ops-2"); !errors.Is(err, domain.ErrReturnSelfVerification) {
		t.Fatalf("recorder verifies: %v", err)
	}
	v, err := ver(2, "checker-3")
	if err != nil || v.BreakdownVerifiedBy == nil || *v.BreakdownVerifiedBy != "checker-3" || v.FeeBearer != domain.FeeBearerPayer {
		t.Fatalf("verify: %+v %v", v, err)
	}
	if _, err := rec("40", "0", "", "ops-2"); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("record after verification: %v", err)
	}
	if _, err := ver(2, "checker-4"); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("verify twice: %v", err)
	}
	if tr05eEvents(t, r.ReturnID, "breakdown-recorded") != 2 || tr05eEvents(t, r.ReturnID, "breakdown-verified") != 1 {
		t.Fatal("events")
	}
	// A REPORTED return records its breakdown with its evidence, not here.
	x2, tr2, r2 := tr05eReturned(t)
	if _, err := testStore.RecordReturnBreakdown(x2.ctx, domain.RecordReturnBreakdownParams{TenantID: x2.tenantID, TransferID: tr2.TransferID, ReturnID: r2.ReturnID,
		Breakdown: domain.ReturnBreakdown{NetCreditedAmount: "1", FeeWithheldAmount: "0", EvidenceRef: "a"}, ActorPrincipalID: "ops-2"}); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("reported: %v", err)
	}
}

// Every attempt is recorded; ids are kept; RECONCILED ends it and a later attempt changes nothing.
func TestTR05d3_AttemptsAreRecordedUntilReconciled(t *testing.T) {
	x, tr, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	p1, err := tr05d3Outcome(x, tr, r, "", "", domain.PendingGLUnavailable)
	if err != nil || p1.Status != domain.ReturnCorrectionPending || p1.CorrectionPendingReason != domain.PendingGLUnavailable ||
		p1.CorrectionAttempts != 1 || p1.CorrectionAttemptedBy != "controller-1" || p1.CorrectionPendingDetail == "" {
		t.Fatalf("first: %+v %v", p1, err)
	}
	p2, err := tr05d3Outcome(x, tr, r, "j-corr", "", domain.PendingICUnavailable)
	if err != nil || p2.CorrectionJournalID != "j-corr" || p2.CorrectionAttempts != 2 || p2.CorrectionPendingReason != domain.PendingICUnavailable {
		t.Fatalf("second: %+v %v", p2, err)
	}
	// A third attempt that resumed past the journal still keeps it.
	p3, err := tr05d3Outcome(x, tr, r, "", "", domain.PendingICUnavailable)
	if err != nil || p3.CorrectionJournalID != "j-corr" {
		t.Fatalf("third: %+v %v", p3, err)
	}
	if _, err := tr05d3Outcome(x, tr, r, "j-other", "", domain.PendingICUnavailable); !errors.Is(err, domain.ErrReturnCorrectionConflict) {
		t.Fatalf("another journal: %v", err)
	}
	done, err := tr05d3Outcome(x, tr, r, "j-corr", "ic-corr", "")
	if err != nil || done.Status != domain.ReturnReconciled || done.ReconciledBy == nil || *done.ReconciledBy != "controller-1" || done.ReconciledAt == nil ||
		done.CorrectionPendingReason != "" || done.CorrectionPendingDetail != "" || done.IntercompanyCorrectionID != "ic-corr" || done.CorrectionAttempts != 4 {
		t.Fatalf("reconciled: %+v %v", done, err)
	}
	again, err := tr05d3Outcome(x, tr, r, "j-x", "ic-x", domain.PendingGLUnavailable)
	if err != nil || again.Status != domain.ReturnReconciled || again.CorrectionAttempts != 4 || again.CorrectionJournalID != "j-corr" {
		t.Fatalf("after reconciled: %+v %v", again, err)
	}
	if tr05eEvents(t, r.ReturnID, "correction-blocked") != 3 || tr05eEvents(t, r.ReturnID, "reconciled") != 1 {
		t.Fatal("events")
	}
	// The economic position still counts the return once.
	if list, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID); list.VerifiedReturnedAmount != "40" || list.NetEconomicAmount != "60" {
		t.Fatalf("position %+v", list)
	}
	// A reported or disputed return is not corrected.
	x2, tr2, r2 := tr05eReturned(t)
	if _, err := tr05d3Outcome(x2, tr2, r2, "", "", domain.PendingBreakdownMissing); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("reported: %v", err)
	}
	// A long downstream message is bounded.
	x3, tr3, r3 := tr05d3Verified(t, true, "40", "0", "")
	long, err := testStore.RecordReturnCorrectionOutcome(x3.ctx, domain.ReturnCorrectionOutcome{TenantID: x3.tenantID, TransferID: tr3.TransferID,
		ReturnID: r3.ReturnID, ActorPrincipalID: "c", PendingReason: domain.PendingGLRefused, PendingDetail: strings.Repeat("é", 5000)})
	if err != nil || len([]rune(long.CorrectionPendingDetail)) != 1000 {
		t.Fatalf("long detail: %d %v", len([]rune(long.CorrectionPendingDetail)), err)
	}
}

// A same-entity return with no fee reconciles with no journal; with a fee it cannot.
func TestTR05d3_ASameEntityReturnReconcilesWithoutAJournal(t *testing.T) {
	x, tr, r := tr05d3Verified(t, false, "40", "0", "")
	done, err := tr05d3Outcome(x, tr, r, "", "", "")
	if err != nil || done.Status != domain.ReturnReconciled || done.CorrectionJournalID != "" {
		t.Fatalf("%+v %v", done, err)
	}
	x, tr, r = tr05d3Verified(t, false, "39", "1", "PAYER")
	if _, err := tr05d3Outcome(x, tr, r, "", "", ""); err == nil || !strings.Contains(err.Error(), "same-entity return with a fee") {
		t.Fatalf("reconcile with a fee: %v", err)
	}
	if _, err := tr05d3Outcome(x, tr, r, "j-1", "", domain.PendingGLRefused); err == nil || !strings.Contains(err.Error(), "posted no journal") {
		t.Fatalf("a journal on a same-entity return: %v", err)
	}
}

// Concurrent attempts: each is counted, the first to reconcile ends it, the rest find it reconciled.
func TestTR05d3_ConcurrentAttemptsReconcileOnce(t *testing.T) {
	x, tr, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := tr05d3Outcome(x, tr, r, "j-corr", "ic-corr", "")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	list, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID)
	if got := list.Returns[0]; got.Status != domain.ReturnReconciled || got.CorrectionAttempts != 1 || tr05eEvents(t, r.ReturnID, "reconciled") != 1 {
		t.Fatalf("%+v", got)
	}
	// Two verifiers of one breakdown: one verifies, the other is refused.
	x2, tr2, r2 := tr05d3Verified(t, false, "", "", "")
	if _, err := testStore.RecordReturnBreakdown(x2.ctx, domain.RecordReturnBreakdownParams{TenantID: x2.tenantID, TransferID: tr2.TransferID, ReturnID: r2.ReturnID,
		Breakdown: domain.ReturnBreakdown{NetCreditedAmount: "40", FeeWithheldAmount: "0", EvidenceRef: "a"}, ActorPrincipalID: "ops-2"}); err != nil {
		t.Fatal(err)
	}
	var ok int
	var mu sync.Mutex
	var wg2 sync.WaitGroup
	for _, who := range []string{"checker-5", "checker-6", "checker-7"} {
		wg2.Add(1)
		go func(who string) {
			defer wg2.Done()
			_, err := testStore.VerifyReturnBreakdown(x2.ctx, domain.VerifyReturnBreakdownParams{TenantID: x2.tenantID, TransferID: tr2.TransferID,
				ReturnID: r2.ReturnID, BreakdownVersion: 1, ActorPrincipalID: who})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
			} else if !errors.Is(err, domain.ErrInvalidReturnTransition) {
				t.Errorf("%s: %v", who, err)
			}
		}(who)
	}
	wg2.Wait()
	if ok != 1 || tr05eEvents(t, r2.ReturnID, "breakdown-verified") != 1 {
		t.Fatalf("%d verified", ok)
	}
}

// The recovery queue: a paying entity's verified and pending returns, oldest attempt first; not reconciled ones.
func TestTR05d3_TheRecoveryQueue(t *testing.T) {
	x, tr, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	entity := r.LegalEntityID
	list, truncated, err := testStore.ListReturnCorrections(x.ctx, x.tenantID, entity, 10)
	if err != nil || truncated || len(list) != 1 || list[0].ReturnID != r.ReturnID || list[0].Status != domain.ReturnVerified {
		t.Fatalf("verified: %+v %v %v", list, truncated, err)
	}
	if _, err := tr05d3Outcome(x, tr, r, "", "", domain.PendingPeriodClosed); err != nil {
		t.Fatal(err)
	}
	list, _, _ = testStore.ListReturnCorrections(x.ctx, x.tenantID, entity, 10)
	if len(list) != 1 || list[0].CorrectionPendingReason != domain.PendingPeriodClosed {
		t.Fatalf("pending: %+v", list)
	}
	if list, _, _ := testStore.ListReturnCorrections(x.ctx, x.tenantID, "another-entity", 10); len(list) != 0 {
		t.Fatalf("another entity: %+v", list)
	}
	if list, _, _ := testStore.ListReturnCorrections(x.ctx, uuid.NewString(), entity, 10); len(list) != 0 {
		t.Fatalf("another tenant: %+v", list)
	}
	if _, err := tr05d3Outcome(x, tr, r, "j", "ic", ""); err != nil {
		t.Fatal(err)
	}
	if list, _, _ := testStore.ListReturnCorrections(x.ctx, x.tenantID, entity, 10); len(list) != 0 {
		t.Fatalf("reconciled still queued: %+v", list)
	}
}

func TestTR05d3_TheQueueIsBoundedAndTruncated(t *testing.T) {
	x, _, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	// The fixture tenant is fresh per test; a second verified return of another transfer of the same entity.
	tr2 := x.submitted(false)
	x.report(uuid.NewString(), tr2.TransferID, "SETTLED", false)
	x.report(uuid.NewString(), tr2.TransferID, "RETURNED", false)
	l, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr2.TransferID)
	ev, err := tr05eEvidence(x, tr2, &l.Returns[0], "5", "ops-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr05eVerify(x, tr2, ev, 1, "checker-2"); err != nil {
		t.Fatal(err)
	}
	list, truncated, err := testStore.ListReturnCorrections(x.ctx, x.tenantID, r.LegalEntityID, 1)
	if err != nil || !truncated || len(list) != 1 {
		t.Fatalf("limit 1: %d %v %v", len(list), truncated, err)
	}
	list, truncated, _ = testStore.ListReturnCorrections(x.ctx, x.tenantID, r.LegalEntityID, 2)
	if truncated || len(list) != 2 {
		t.Fatalf("limit 2: %d %v", len(list), truncated)
	}
}

// Another tenant reads and changes nothing, also as the application role.
func TestTR05d3_CorrectionsAreTenantScoped(t *testing.T) {
	x, tr, r := tr05d3Verified(t, true, "", "", "")
	other := uuid.NewString()
	octx := svcmiddleware.WithTenant(context.Background(), other)
	if _, _, err := testStore.GetTransferReturn(octx, other, tr.TransferID, r.ReturnID); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("get: %v", err)
	}
	if _, err := testStore.RecordReturnBreakdown(octx, domain.RecordReturnBreakdownParams{TenantID: other, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		Breakdown: domain.ReturnBreakdown{NetCreditedAmount: "40", FeeWithheldAmount: "0", EvidenceRef: "a"}, ActorPrincipalID: "x"}); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("breakdown: %v", err)
	}
	if _, err := testStore.RecordReturnCorrectionOutcome(octx, domain.ReturnCorrectionOutcome{TenantID: other, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		ActorPrincipalID: "x", PendingReason: domain.PendingGLRefused}); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("outcome: %v", err)
	}
	if _, _, err := testStore.GetTransferReturn(x.ctx, x.tenantID, tr.TransferID, uuid.NewString()); !errors.Is(err, domain.ErrTransferReturnNotFound) {
		t.Fatalf("unknown return: %v", err)
	}
	bg := context.Background()
	for _, stmt := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr04_app') THEN
			CREATE ROLE tr04_app LOGIN PASSWORD 'tr04' NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`GRANT USAGE ON SCHEMA public TO tr04_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tr04_app`,
	} {
		if _, err := testPool.Exec(bg, stmt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testPool.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = "tr04_app", "tr04"
	appPool, err := pgxpool.NewWithConfig(bg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer appPool.Close()
	app := store.New(appPool, zap.NewNop(), store.WithEventRegion("uk"))
	if list, _, err := app.ListReturnCorrections(svcmiddleware.WithTenant(bg, other), other, r.LegalEntityID, 10); err != nil || len(list) != 0 {
		t.Fatalf("app role, other tenant: %+v %v", list, err)
	}
	if list, _, err := app.ListReturnCorrections(x.ctx, x.tenantID, r.LegalEntityID, 10); err != nil || len(list) != 1 {
		t.Fatalf("app role, own tenant (control): %+v %v", list, err)
	}
	// An update as the application role in another tenant's transaction reaches no row.
	var n int64
	if err := app.InTx(bg, other, func(tx pgx.Tx) error {
		tag, err := tx.Exec(bg, `UPDATE treasury_transfer_returns SET correction_attempts = correction_attempts + 1 WHERE return_id = $1`, r.ReturnID)
		n = tag.RowsAffected()
		return err
	}); err != nil || n != 0 {
		t.Fatalf("app role cross-tenant update: %d %v", n, err)
	}
	// Done through the application role in its own tenant, the whole flow works (RLS forced, no superuser).
	if _, err := app.RecordReturnBreakdown(x.ctx, domain.RecordReturnBreakdownParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		Breakdown: domain.ReturnBreakdown{NetCreditedAmount: "40", FeeWithheldAmount: "0", EvidenceRef: "a"}, ActorPrincipalID: "ops-2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.VerifyReturnBreakdown(x.ctx, domain.VerifyReturnBreakdownParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		BreakdownVersion: 1, ActorPrincipalID: "checker-3"}); err != nil {
		t.Fatal(err)
	}
	if got, err := app.RecordReturnCorrectionOutcome(x.ctx, domain.ReturnCorrectionOutcome{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		ActorPrincipalID: "c", CorrectionJournalID: "j", IntercompanyCorrectionID: "ic"}); err != nil || got.Status != domain.ReturnReconciled {
		t.Fatalf("app role reconcile: %+v %v", got, err)
	}
}

// Raw SQL cannot bend the breakdown or correction rules; each refusal has a valid control.
func TestTR05d3_TheDatabaseHoldsTheRules(t *testing.T) {
	_, _, r := tr05d3Verified(t, true, "", "", "")
	bg := context.Background()
	exec := func(q string) error { _, err := testPool.Exec(bg, q); return err }
	// The migration lifts forced RLS for its backfill and restores it.
	var forced bool
	if err := testPool.QueryRow(bg, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'treasury_transfer_returns'`).Scan(&forced); err != nil || !forced {
		t.Fatalf("forced RLS after 000035: %v %v", forced, err)
	}
	id := "'" + r.ReturnID + "'"
	upd := func(set string) string {
		return `UPDATE treasury_transfer_returns SET ` + set + ` WHERE return_id = ` + id
	}
	bd := func(net, fee, bearer string) string {
		return upd(`net_credited_amount = ` + net + `, fee_withheld_amount = ` + fee + `, fee_bearer = ` + bearer +
			`, breakdown_evidence_ref = 'a', breakdown_recorded_by = 'ops-2', breakdown_recorded_at = now(), breakdown_version = breakdown_version + 1`)
	}
	for name, tc := range map[string]struct{ q, want string }{
		"net + fee is not gross":      {bd("39", "2", "'PAYER'"), "transfer_return_breakdown_whole"},
		"nothing credited":            {bd("0", "40", "'PAYER'"), "transfer_return_breakdown_whole"},
		"a fee without a bearer":      {bd("39", "1", "NULL"), "transfer_return_breakdown_whole"},
		"a zero fee with a bearer":    {bd("40", "0", "'PAYER'"), "transfer_return_breakdown_whole"},
		"an unknown bearer":           {bd("39", "1", "'BANK'"), "transfer_return_fee_bearer_known"},
		"a breakdown without version": {upd(`net_credited_amount = 40, fee_withheld_amount = 0, breakdown_evidence_ref = 'a', breakdown_recorded_by = 'o', breakdown_recorded_at = now()`), "by raising its version by one"},
		"a breakdown half written":    {upd(`net_credited_amount = 40, breakdown_version = breakdown_version + 1`), "transfer_return_breakdown_whole"},
		"verified with nothing":       {upd(`breakdown_verified_by = 'c', breakdown_verified_at = now()`), "transfer_return_breakdown_whole"},
		"pending without a reason":    {upd(`status = 'CORRECTION_PENDING', correction_attempts = 1, correction_attempted_by = 'c', correction_attempted_at = now()`), "transfer_return_correction_pending"},
		"an unknown reason":           {upd(`status = 'CORRECTION_PENDING', correction_pending_reason = 'BECAUSE', correction_attempts = 1, correction_attempted_by = 'c', correction_attempted_at = now()`), "transfer_return_correction_pending"},
		"pending without an attempt":  {upd(`status = 'CORRECTION_PENDING', correction_pending_reason = 'GL_REFUSED'`), "raising its count by one"},
		"an attempt without a person": {upd(`status = 'CORRECTION_PENDING', correction_pending_reason = 'GL_REFUSED', correction_attempts = 1`), "transfer_return_correction_attempt"},
		"reconciled without breakdown": {upd(`status = 'RECONCILED', correction_journal_id = 'j', intercompany_correction_id = 'ic', correction_attempts = 1,
			correction_attempted_by = 'c', correction_attempted_at = now(), reconciled_by = 'c', reconciled_at = now()`), "transfer_return_reconciled"},
		"an ic correction before its journal": {upd(`status = 'CORRECTION_PENDING', correction_pending_reason = 'GL_REFUSED', intercompany_correction_id = 'ic',
			correction_attempts = 1, correction_attempted_by = 'c', correction_attempted_at = now()`), "transfer_return_correction_ids"},
	} {
		if err := exec(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// Valid: a breakdown recorded after verification, by version.
	if err := exec(bd("39", "1", "'RECEIVER'")); err != nil {
		t.Fatalf("valid breakdown (control): %v", err)
	}
	for name, tc := range map[string]struct{ q, want string }{
		"verified by its recorder":   {upd(`breakdown_verified_by = 'ops-2', breakdown_verified_at = now()`), "transfer_return_breakdown_independent"},
		"verified while changed":     {upd(`breakdown_verified_by = 'c', breakdown_verified_at = now(), fee_bearer = 'PAYER', breakdown_version = breakdown_version + 1`), "verified once, as it was recorded"},
		"an attempt and a breakdown": {upd(`net_credited_amount = 38, fee_withheld_amount = 2, breakdown_version = breakdown_version + 1, status = 'CORRECTION_PENDING', correction_pending_reason = 'GL_REFUSED', correction_attempts = 1, correction_attempted_by = 'c', correction_attempted_at = now()`), "fee breakdown is recorded with its evidence"},
	} {
		if err := exec(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	if err := exec(upd(`breakdown_verified_by = 'c', breakdown_verified_at = now()`)); err != nil {
		t.Fatalf("valid breakdown verification (control): %v", err)
	}
	for name, tc := range map[string]struct{ q, want string }{
		"breakdown changed once verified": {bd("38", "2", "'PAYER'"), "until the breakdown is verified"},
		"verification changed":            {upd(`breakdown_verified_by = 'd'`), "verified once"},
		"a receiver-borne fee reconciled": {upd(`status = 'RECONCILED', correction_journal_id = 'j', intercompany_correction_id = 'ic', correction_attempts = 1,
			correction_attempted_by = 'c', correction_attempted_at = now(), reconciled_by = 'c', reconciled_at = now()`), "only a fee the paying entity bears"},
	} {
		if err := exec(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// A payer-borne fee: a new return (the bearer above is fixed). Reconciling needs the journal and the pair, by the
	// attempt that corrected it.
	_, tr2, r2 := tr05d3Verified(t, true, "39", "1", "PAYER")
	id2 := "'" + r2.ReturnID + "'"
	upd2 := func(set string) string {
		return `UPDATE treasury_transfer_returns SET ` + set + ` WHERE return_id = ` + id2
	}
	attempt := `correction_attempts = 1, correction_attempted_by = 'c', correction_attempted_at = now()`
	for name, tc := range map[string]struct{ q, want string }{
		"reconciled without a journal":   {upd2(`status = 'RECONCILED', ` + attempt + `, reconciled_by = 'c', reconciled_at = now()`), "only with its correction journal"},
		"reconciled without the pair":    {upd2(`status = 'RECONCILED', correction_journal_id = 'j', ` + attempt + `, reconciled_by = 'c', reconciled_at = now()`), "only with its correction journal"},
		"reconciled by someone else":     {upd2(`status = 'RECONCILED', correction_journal_id = 'j', intercompany_correction_id = 'ic', ` + attempt + `, reconciled_by = 'd', reconciled_at = now()`), "by the attempt that corrected it"},
		"reconciled without an attempt":  {upd2(`status = 'RECONCILED', correction_journal_id = 'j', intercompany_correction_id = 'ic', reconciled_by = 'c', reconciled_at = now()`), "raising its count by one"},
		"reconciled with a reason":       {upd2(`status = 'RECONCILED', correction_pending_reason = 'GL_REFUSED', correction_journal_id = 'j', intercompany_correction_id = 'ic', ` + attempt + `, reconciled_by = 'c', reconciled_at = now()`), "transfer_return_correction_pending"},
		"reconciled without a timestamp": {upd2(`status = 'RECONCILED', correction_journal_id = 'j', intercompany_correction_id = 'ic', ` + attempt + `, reconciled_by = 'c'`), "transfer_return_reconciled"},
	} {
		if err := exec(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	if err := exec(upd2(`status = 'CORRECTION_PENDING', correction_pending_reason = 'IC_UNAVAILABLE', ` + attempt + `, reconciled_by = 'c', reconciled_at = now()`)); err == nil ||
		!strings.Contains(err.Error(), "transfer_return_reconciled") {
		t.Fatalf("a pending attempt recorded as reconciled: %v", err)
	}
	if err := exec(upd2(`status = 'CORRECTION_PENDING', correction_pending_reason = 'IC_UNAVAILABLE', correction_journal_id = 'j', ` + attempt)); err != nil {
		t.Fatalf("valid pending attempt (control): %v", err)
	}
	for name, tc := range map[string]struct{ q, want string }{
		"the journal replaced":   {upd2(`correction_journal_id = 'j2', correction_attempts = 2`), "recorded once"},
		"the journal removed":    {upd2(`correction_journal_id = NULL, correction_attempts = 2`), "recorded once"},
		"an attempt not counted": {upd2(`correction_pending_reason = 'GL_REFUSED'`), "raising its count by one"},
		"the count skipped":      {upd2(`correction_pending_reason = 'GL_REFUSED', correction_attempts = 3`), "raising its count by one"},
		"back to verified":       {upd2(`status = 'VERIFIED', correction_pending_reason = NULL, correction_attempts = 2`), "cannot go from CORRECTION_PENDING to VERIFIED"},
		"disputed once pending":  {upd2(`status = 'DISPUTED', correction_pending_reason = NULL, dispute_reason = 'r', disputed_by = 'p', disputed_at = now()`), "cannot go from CORRECTION_PENDING to DISPUTED"},
	} {
		if err := exec(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	if err := exec(upd2(`status = 'RECONCILED', correction_pending_reason = NULL, correction_pending_detail = NULL, intercompany_correction_id = 'ic',
		correction_attempts = 2, correction_attempted_by = 'c', reconciled_by = 'c', reconciled_at = now()`)); err != nil {
		t.Fatalf("valid reconcile (control): %v", err)
	}
	if err := exec(upd2(`correction_pending_detail = 'x'`)); err == nil || !strings.Contains(err.Error(), "can no longer change") {
		t.Fatalf("change a reconciled return: %v", err)
	}
	// A breakdown recorded with evidence while REPORTED needs the evidence's version raised with it, and is verified
	// by the evidence's verifier.
	x3, tr3, r3 := tr05eReturned(t)
	id3 := "'" + r3.ReturnID + "'"
	if err := exec(`UPDATE treasury_transfer_returns SET net_credited_amount = 1, fee_withheld_amount = 0, breakdown_evidence_ref = 'a', breakdown_recorded_by = 'o',
		breakdown_recorded_at = now(), breakdown_version = 1, returned_amount = 1, currency_code = 'USD', value_date = current_date, evidence_ref = 'a', reason = 'r',
		evidence_recorded_by = 'o', evidence_recorded_at = now() WHERE return_id = ` + id3); err == nil || !strings.Contains(err.Error(), "by raising its version by one") {
		t.Fatalf("evidence version not raised: %v", err)
	}
	ev, _ := testStore.RecordReturnEvidence(x3.ctx, domain.RecordReturnEvidenceParams{TenantID: x3.tenantID, TransferID: tr3.TransferID, ReturnID: r3.ReturnID,
		ReturnedAmount: "40", CurrencyCode: "USD", ValueDate: time.Now().UTC().Format("2006-01-02"), EvidenceRef: "s", Reason: "r", ActorPrincipalID: "ops-1",
		Breakdown: &domain.ReturnBreakdown{NetCreditedAmount: "40", FeeWithheldAmount: "0"}})
	if err := exec(`UPDATE treasury_transfer_returns SET net_credited_amount = 39, fee_withheld_amount = 1, fee_bearer = 'PAYER',
		breakdown_version = breakdown_version + 1 WHERE return_id = ` + id3); err == nil || !strings.Contains(err.Error(), "fee breakdown is recorded with its evidence") {
		t.Fatalf("breakdown changed while reported without the evidence: %v", err)
	}
	if err := exec(`UPDATE treasury_transfer_returns SET status = 'VERIFIED', verified_by = 'c', verified_at = now(), residual = 60 WHERE return_id = ` + id3); err == nil ||
		!strings.Contains(err.Error(), "verified with it") {
		t.Fatalf("breakdown left unverified: %v", err)
	}
	if err := exec(`UPDATE treasury_transfer_returns SET status = 'VERIFIED', verified_by = 'c', verified_at = now(), residual = 60, breakdown_verified_by = 'd',
		breakdown_verified_at = now() WHERE return_id = ` + id3); err == nil || !strings.Contains(err.Error(), "verified once, as it was recorded") {
		t.Fatalf("breakdown verified by another: %v", err)
	}
	if err := exec(`UPDATE treasury_transfer_returns SET breakdown_verified_by = 'c', breakdown_verified_at = now() WHERE return_id = ` + id3); err == nil ||
		!strings.Contains(err.Error(), "verified once, as it was recorded") {
		t.Fatalf("breakdown verified while reported: %v", err)
	}
	if err := exec(`UPDATE treasury_transfer_returns SET status = 'VERIFIED', verified_by = 'c', verified_at = now(), residual = 60, breakdown_verified_by = 'c',
		breakdown_verified_at = now() WHERE return_id = ` + id3); err != nil {
		t.Fatalf("valid verification with breakdown (control): %v", err)
	}
	// A return born with a correction (the fixtures above reset the tables; tr3 is the live transfer).
	if err := exec(`INSERT INTO treasury_transfer_returns (tenant_id, legal_entity_id, transfer_id, payment_id, payment_generation,
		reported_payment_status, source_event_id, source_payload_hash, reported_at, correction_attempts, correction_attempted_by, correction_attempted_at,
		correction_journal_id)
		SELECT t.tenant_id, a.legal_entity_id, t.transfer_id, t.settlement_payment_id, t.payment_generation, 'RETURNED', 'ev', 'h', now(), 1, 'c', now(), 'j'
		FROM treasury_transfers t JOIN bank_accounts a ON a.bank_account_id = t.source_bank_account_id WHERE t.transfer_id = '` + tr3.TransferID + `'`); err == nil ||
		!strings.Contains(err.Error(), "starts REPORTED without evidence") {
		t.Fatalf("born corrected: %v", err)
	}
	_ = ev
	_ = tr2
}

// 000035 down is refused once a breakdown or correction is recorded; without one it reverts to the 000031 rules and
// applies again. The up refuses a hand-written RECONCILED row and gives a hand-written CORRECTION_PENDING its reason.
func TestTR05d3_MigrationDownAndUp(t *testing.T) {
	x, tr, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// 000038 (TR-05b3) builds on these columns and goes down first, as golang-migrate runs them.
	down, up := read("000038_posting_resumer.down.sql")+"\n"+read("000035_transfer_return_corrections.down.sql"), read("000035_transfer_return_corrections.up.sql")
	bg := context.Background()
	run := func(stmts ...string) error {
		tx, err := testPool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(bg) //nolint:errcheck // never committed
		for _, q := range stmts {
			if _, err := tx.Exec(bg, q); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000035 down refused") {
		t.Fatalf("down with a breakdown recorded: %v", err)
	}
	clear := `SET LOCAL session_replication_role = replica`
	wipe := `UPDATE treasury_transfer_returns SET net_credited_amount = NULL, fee_withheld_amount = NULL, fee_bearer = NULL, breakdown_evidence_ref = NULL,
		breakdown_version = 0, breakdown_recorded_by = NULL, breakdown_recorded_at = NULL, breakdown_verified_by = NULL, breakdown_verified_at = NULL`
	if err := run(clear, wipe, down, `SET LOCAL session_replication_role = origin`,
		// The 000031 guard is back: a row with no breakdown columns verifies and disputes as before.
		`UPDATE treasury_transfer_returns SET status = 'DISPUTED', dispute_reason = 'r', disputed_by = 'p', disputed_at = now() WHERE return_id = '`+r.ReturnID+`'`,
		up); err != nil {
		t.Fatalf("down/up: %v", err)
	}
	if err := run(clear, wipe, down, `UPDATE treasury_transfer_returns SET status = 'RECONCILED' WHERE return_id = '`+r.ReturnID+`'`, up); err == nil ||
		!strings.Contains(err.Error(), "RECONCILED without a recorded correction") {
		t.Fatalf("up over a hand-written RECONCILED: %v", err)
	}
	var reason string
	if err := run(clear, wipe, down, `UPDATE treasury_transfer_returns SET status = 'CORRECTION_PENDING' WHERE return_id = '`+r.ReturnID+`'`, up,
		`SELECT correction_pending_reason FROM treasury_transfer_returns WHERE return_id = '`+r.ReturnID+`'`); err != nil {
		t.Fatalf("up over a hand-written CORRECTION_PENDING: %v", err)
	}
	tx, _ := testPool.Begin(bg)
	defer tx.Rollback(bg) //nolint:errcheck // never committed
	for _, q := range []string{clear, wipe, down, `UPDATE treasury_transfer_returns SET status = 'CORRECTION_PENDING' WHERE return_id = '` + r.ReturnID + `'`, up} {
		if _, err := tx.Exec(bg, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(bg, `SELECT correction_pending_reason FROM treasury_transfer_returns WHERE return_id = $1`, r.ReturnID).Scan(&reason); err != nil ||
		reason != domain.PendingBreakdownMissing {
		t.Fatalf("backfilled reason %q %v", reason, err)
	}
	_ = x
	_ = tr
}
