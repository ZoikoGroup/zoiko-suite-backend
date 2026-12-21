//go:build integration

package store_test

// Tracker TR-05e (CTO directive ZS-FIN-CTO-002 T10; migration 000031): a completed transfer whose payment BNK-07
// reports returned keeps its COMPLETED lifecycle and gains a linked return aggregate: REPORTED, evidence recorded by
// one person, VERIFIED by another, or DISPUTED; its net economic position is its amount less its verified returns.

import (
	"context"
	"encoding/json"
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

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

// tr05eReturned is a COMPLETED 100 USD transfer whose settling payment BNK-07 has reported returned.
func tr05eReturned(t *testing.T) (*tr05, *domain.TreasuryTransfer, *domain.TransferReturn) {
	t.Helper()
	x := newTR05(t)
	tr := x.submitted(false)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	if got := x.get(tr.TransferID); got.Status != domain.TransferCompleted {
		t.Fatalf("fixture: transfer %s, want COMPLETED", got.Status)
	}
	x.report(uuid.NewString(), tr.TransferID, "RETURNED", false)
	list, err := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID)
	if err != nil || len(list.Returns) != 1 {
		t.Fatalf("fixture: returns %+v %v", list, err)
	}
	return x, x.get(tr.TransferID), &list.Returns[0]
}

func tr05eEvidence(x *tr05, tr *domain.TreasuryTransfer, r *domain.TransferReturn, amount domain.Decimal, by string) (*domain.TransferReturn, error) {
	return testStore.RecordReturnEvidence(x.ctx, domain.RecordReturnEvidenceParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		ReturnedAmount: amount, CurrencyCode: "USD", ValueDate: time.Now().UTC().Format("2006-01-02"), EvidenceRef: "stmt-line-7",
		Reason: "beneficiary account closed", ActorPrincipalID: by})
}

func tr05eVerify(x *tr05, tr *domain.TreasuryTransfer, r *domain.TransferReturn, version int, by string) (*domain.TransferReturn, error) {
	return testStore.VerifyTransferReturn(x.ctx, domain.VerifyReturnParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		EvidenceVersion: version, ActorPrincipalID: by})
}

// BNK-07's return of the settling payment is recorded once, linked to its event; the transfer stays COMPLETED.
func TestTR05e_AReturnAfterCompletionIsALinkedAggregate(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	ev := uuid.NewString()
	x.report(ev, tr.TransferID, "RETURNED", false)
	if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateCompleted) {
		t.Fatalf("return of a completed transfer: inbox %q, want completed", st)
	}
	got := x.get(tr.TransferID)
	if got.Status != domain.TransferCompleted || got.SettledAt == nil || got.ReturnReason != "" {
		t.Fatalf("the transfer changed: %+v", got)
	}
	list, err := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID)
	if err != nil || len(list.Returns) != 1 {
		t.Fatalf("returns %+v %v", list, err)
	}
	r := list.Returns[0]
	if r.Status != domain.ReturnReported || r.PaymentID != got.SettlementPaymentID || r.PaymentGeneration != 1 || r.SourceEventID != ev ||
		r.ReportedPaymentStatus != "RETURNED" || r.FinalitySource != "STATEMENT" || r.SourcePayloadHash == "" ||
		!r.ReportedAt.Equal(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)) || r.EvidenceVersion != 0 || r.ReturnedAmount != "" {
		t.Fatalf("return %+v", r)
	}
	// Reported, not verified: nothing is deducted yet.
	if list.OriginalStatus != domain.TransferCompleted || list.NetEconomicAmount != "100" || list.VerifiedReturnedAmount != "0" || list.UnverifiedReturns != 1 {
		t.Fatalf("summary %+v", list)
	}
	if n := tr05eEvents(t, r.ReturnID, "reported"); n != 1 {
		t.Fatalf("%d reported events", n)
	}

	// The same report again (a redelivery under a new event id) finds the return.
	ev2 := uuid.NewString()
	x.report(ev2, tr.TransferID, "RETURNED", false)
	if st := x.inboxState(x.tenantID, ev2); st != string(inbox.StateCompleted) {
		t.Fatalf("second report: inbox %q", st)
	}
	if list, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID); len(list.Returns) != 1 || tr05eEvents(t, r.ReturnID, "reported") != 1 {
		t.Fatalf("a second report recorded another return: %+v", list)
	}
	// A late settlement report changes nothing.
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	if got := x.get(tr.TransferID); got.Status != domain.TransferCompleted {
		t.Fatalf("late settlement: %s", got.Status)
	}
}

// What contradicts the settlement is quarantined: another payment's return, a rejection or cancellation after
// settlement, a return with no time.
func TestTR05e_ContradictoryReportsAreQuarantined(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(false)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	for name, send := range map[string]func(ev string){
		"another payment returned": func(ev string) {
			// Same transfer and generation, a different BNK-07 payment id.
			tr05eReportPayment(x, ev, tr.TransferID, "pay-someone-else", "RETURNED", "2026-12-18T10:00:00Z")
		},
		"a return with no time": func(ev string) {
			tr05eReportPayment(x, ev, tr.TransferID, "pay-treasury-transfer:"+tr.TransferID, "RETURNED", "")
		},
		"rejected after settlement":  func(ev string) { x.report(ev, tr.TransferID, "REJECTED", false) },
		"cancelled after settlement": func(ev string) { x.report(ev, tr.TransferID, "CANCELLED", false) },
	} {
		ev := uuid.NewString()
		send(ev)
		if st := x.inboxState(x.tenantID, ev); st != string(inbox.StateQuarantine) {
			t.Fatalf("%s: inbox %q, want quarantine", name, st)
		}
		// Refused as a contradiction at once, not quarantined after failing every attempt.
		if code := tr05eInboxErrorCode(t, x.tenantID, ev); code != "POISON_MESSAGE" {
			t.Fatalf("%s: inbox error %q, want POISON_MESSAGE", name, code)
		}
	}
	if list, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID); len(list.Returns) != 0 {
		t.Fatalf("a contradictory report recorded a return: %+v", list.Returns)
	}
	// An open conflict decides nothing.
	ev := uuid.NewString()
	x.report(ev, tr.TransferID, "RETURNED", true)
	if list, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID); len(list.Returns) != 0 {
		t.Fatalf("an open conflict recorded a return")
	}
}

// One person records the evidence, another verifies the recording they read; the net position follows.
func TestTR05e_TwoPeopleVerifyTheEvidence(t *testing.T) {
	x, tr, r := tr05eReturned(t)
	if _, err := tr05eVerify(x, tr, r, 1, "checker-1"); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("verify before evidence: %v", err)
	}
	ev, err := tr05eEvidence(x, tr, r, "30", "ops-1")
	if err != nil || ev.EvidenceVersion != 1 || ev.ReturnedAmount != "30" || ev.EvidenceRecordedBy != "ops-1" || ev.Status != domain.ReturnReported {
		t.Fatalf("evidence %+v %v", ev, err)
	}
	// Recorded again before verification: version 2. A verifier who read version 1 is refused.
	if ev, err = tr05eEvidence(x, tr, r, "40.5", "ops-2"); err != nil || ev.EvidenceVersion != 2 || ev.ReturnedAmount != "40.5" {
		t.Fatalf("second evidence %+v %v", ev, err)
	}
	if _, err := tr05eVerify(x, tr, r, 1, "checker-1"); !errors.Is(err, domain.ErrReturnEvidenceChanged) {
		t.Fatalf("verify of an old recording: %v", err)
	}
	if _, err := tr05eVerify(x, tr, r, 2, "ops-2"); !errors.Is(err, domain.ErrReturnSelfVerification) {
		t.Fatalf("self-verification: %v", err)
	}
	v, err := tr05eVerify(x, tr, r, 2, "ops-1") // recorded the first version, not this one: independent of this recording
	if err != nil || v.Status != domain.ReturnVerified || v.VerifiedBy == nil || *v.VerifiedBy != "ops-1" || v.Residual != "59.5" || v.VerifiedAt == nil {
		t.Fatalf("verified %+v %v", v, err)
	}
	list, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID)
	if list.OriginalStatus != domain.TransferCompleted || list.OriginalAmount != "100" || list.VerifiedReturnedAmount != "40.5" ||
		list.NetEconomicAmount != "59.5" || list.UnverifiedReturns != 0 {
		t.Fatalf("summary %+v", list)
	}
	if x.get(tr.TransferID).Status != domain.TransferCompleted {
		t.Fatal("verification changed the transfer")
	}
	// Verified: the evidence is fixed and the verification happens once.
	if _, err := tr05eEvidence(x, tr, r, "1", "ops-3"); !errors.Is(err, domain.ErrInvalidReturnTransition) || !strings.Contains(err.Error(), "is VERIFIED") {
		t.Fatalf("evidence after verification: %v", err)
	}
	if _, err := tr05eVerify(x, tr, r, 2, "checker-2"); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("second verification: %v", err)
	}
	for fact, want := range map[string]int{"evidence-recorded": 2, "verified": 1} {
		if n := tr05eEvents(t, r.ReturnID, fact); n != want {
			t.Fatalf("%d %s events, want %d", n, fact, want)
		}
	}
}

// The evidence is checked against the transfer: no more than it paid, its currency, a value date from its settlement
// day to today, a reference and a reason.
func TestTR05e_EvidenceIsCheckedAgainstTheTransfer(t *testing.T) {
	x, tr, r := tr05eReturned(t)
	settledDay := tr.SettledAt.UTC().Format("2006-01-02")
	dayBefore := tr.SettledAt.UTC().AddDate(0, 0, -1).Format("2006-01-02")
	tomorrow := time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")
	base := domain.RecordReturnEvidenceParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID, ReturnedAmount: "10",
		CurrencyCode: "USD", ValueDate: settledDay, EvidenceRef: "ref", Reason: "why", ActorPrincipalID: "ops-1"}
	for name, tc := range map[string]struct {
		edit func(p *domain.RecordReturnEvidenceParams)
		want error
	}{
		"another currency":    {func(p *domain.RecordReturnEvidenceParams) { p.CurrencyCode = "EUR" }, domain.ErrReturnCurrencyMismatch},
		"before settlement":   {func(p *domain.RecordReturnEvidenceParams) { p.ValueDate = dayBefore }, domain.ErrInvalidReturnEvidence},
		"in the future":       {func(p *domain.RecordReturnEvidenceParams) { p.ValueDate = tomorrow }, domain.ErrInvalidReturnEvidence},
		"not a date":          {func(p *domain.RecordReturnEvidenceParams) { p.ValueDate = "19/12/2026" }, domain.ErrInvalidReturnEvidence},
		"no reference":        {func(p *domain.RecordReturnEvidenceParams) { p.EvidenceRef = "  " }, domain.ErrInvalidReturnEvidence},
		"no reason":           {func(p *domain.RecordReturnEvidenceParams) { p.Reason = "" }, domain.ErrInvalidReturnEvidence},
		"zero":                {func(p *domain.RecordReturnEvidenceParams) { p.ReturnedAmount = "0" }, domain.ErrInvalidReturnEvidence},
		"unknown return":      {func(p *domain.RecordReturnEvidenceParams) { p.ReturnID = uuid.NewString() }, domain.ErrTransferReturnNotFound},
		"another transfer id": {func(p *domain.RecordReturnEvidenceParams) { p.TransferID = uuid.NewString() }, domain.ErrTransferNotFound},
	} {
		p := base
		tc.edit(&p)
		if _, err := testStore.RecordReturnEvidence(x.ctx, p); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	// The settlement day itself and a lower-case currency are accepted.
	p := base
	p.CurrencyCode = "usd"
	if ev, err := testStore.RecordReturnEvidence(x.ctx, p); err != nil || ev.CurrencyCode != "USD" || ev.ValueDate != settledDay {
		t.Fatalf("valid evidence: %+v %v", ev, err)
	}
	// More than the transfer paid is never verified: the residual would be negative.
	ev, err := tr05eEvidence(x, tr, r, "100.01", "ops-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr05eVerify(x, tr, r, ev.EvidenceVersion, "checker-1"); !errors.Is(err, domain.ErrReturnExceedsTransfer) {
		t.Fatalf("verify above the amount: %v", err)
	}
	// Exactly the amount is a full return: residual 0.
	ev, _ = tr05eEvidence(x, tr, r, "100", "ops-1")
	if v, err := tr05eVerify(x, tr, r, ev.EvidenceVersion, "checker-1"); err != nil || v.Residual != "0" {
		t.Fatalf("full return: %+v %v", v, err)
	}
}

// A dispute stops the return counting; a disputed return changes no more.
func TestTR05e_ADisputedReturnCountsForNothing(t *testing.T) {
	x, tr, r := tr05eReturned(t)
	ev, _ := tr05eEvidence(x, tr, r, "25", "ops-1")
	if _, err := tr05eVerify(x, tr, r, ev.EvidenceVersion, "checker-1"); err != nil {
		t.Fatal(err)
	}
	d, err := testStore.DisputeTransferReturn(x.ctx, domain.DisputeReturnParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		Reason: "the statement shows the funds re-credited to the beneficiary", ActorPrincipalID: "controller-1"})
	if err != nil || d.Status != domain.ReturnDisputed || d.DisputedBy == nil || *d.DisputedBy != "controller-1" || d.VerifiedBy == nil {
		t.Fatalf("dispute %+v %v", d, err)
	}
	list, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID)
	if list.NetEconomicAmount != "100" || list.VerifiedReturnedAmount != "0" {
		t.Fatalf("a disputed return still counts: %+v", list)
	}
	if _, err := testStore.DisputeTransferReturn(x.ctx, domain.DisputeReturnParams{TenantID: x.tenantID, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		Reason: "again", ActorPrincipalID: "controller-1"}); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("second dispute: %v", err)
	}
	if _, err := tr05eEvidence(x, tr, r, "1", "ops-1"); !errors.Is(err, domain.ErrInvalidReturnTransition) {
		t.Fatalf("evidence on a disputed return: %v", err)
	}
	if n := tr05eEvents(t, r.ReturnID, "disputed"); n != 1 {
		t.Fatalf("%d disputed events", n)
	}
}

// Two verifiers at once: one verification is recorded.
func TestTR05e_ConcurrentVerificationsRecordOne(t *testing.T) {
	x, tr, r := tr05eReturned(t)
	ev, _ := tr05eEvidence(x, tr, r, "60", "ops-1")
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = tr05eVerify(x, tr, r, ev.EvidenceVersion, "checker-"+string(rune('a'+i)))
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, domain.ErrInvalidReturnTransition):
			t.Fatalf("unexpected: %v", err)
		}
	}
	if ok != 1 || tr05eEvents(t, r.ReturnID, "verified") != 1 {
		t.Fatalf("%d verifications recorded", ok)
	}
}

// Another tenant sees nothing and changes nothing.
func TestTR05e_ReturnsAreTenantScoped(t *testing.T) {
	x, tr, r := tr05eReturned(t)
	other := uuid.NewString()
	octx := svcmiddleware.WithTenant(context.Background(), other)
	if _, err := testStore.ListTransferReturns(octx, other, tr.TransferID); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("other tenant list: %v", err)
	}
	if _, err := testStore.RecordReturnEvidence(octx, domain.RecordReturnEvidenceParams{TenantID: other, TransferID: tr.TransferID, ReturnID: r.ReturnID,
		ReturnedAmount: "1", CurrencyCode: "USD", ValueDate: time.Now().UTC().Format("2006-01-02"), EvidenceRef: "r", Reason: "r", ActorPrincipalID: "x"}); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("other tenant evidence: %v", err)
	}
	// As the application role (no superuser, no RLS bypass), another tenant's transaction reads no return; the
	// transfer's own tenant reads it.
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
	count := func(tenant string) int {
		var n int
		if err := app.InTx(bg, tenant, func(tx pgx.Tx) error {
			return tx.QueryRow(bg, `SELECT count(*) FROM treasury_transfer_returns`).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(other); n != 0 {
		t.Fatalf("other tenant reads %d returns", n)
	}
	if n := count(x.tenantID); n != 1 {
		t.Fatalf("own tenant reads %d returns (control)", n)
	}
	if _, err := app.ListTransferReturns(svcmiddleware.WithTenant(bg, other), other, tr.TransferID); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("application role, other tenant: %v", err)
	}
	if list, _ := testStore.ListTransferReturns(x.ctx, x.tenantID, tr.TransferID); list.Returns[0].EvidenceVersion != 0 {
		t.Fatal("the other tenant's write landed")
	}
}

// Raw SQL cannot bend the rules.
func TestTR05e_TheDatabaseHoldsTheRules(t *testing.T) {
	x, tr, r := tr05eReturned(t)
	ev, _ := tr05eEvidence(x, tr, r, "20", "ops-1")
	open := x.submitted(false) // SUBMITTED, not COMPLETED
	bg := context.Background()
	exec := func(q string) error { _, err := testPool.Exec(bg, q); return err }
	id := "'" + r.ReturnID + "'"
	insert := func(transferID, paymentID, status string) string {
		return `INSERT INTO treasury_transfer_returns (tenant_id, legal_entity_id, transfer_id, payment_id, payment_generation, status,
			reported_payment_status, source_event_id, source_payload_hash, reported_at)
			SELECT t.tenant_id, a.legal_entity_id, t.transfer_id, '` + paymentID + `', 1, '` + status + `', 'RETURNED', 'ev', 'h', now()
			FROM treasury_transfers t JOIN bank_accounts a ON a.bank_account_id = t.source_bank_account_id
			WHERE t.transfer_id = '` + transferID + `'`
	}
	for name, tc := range map[string]struct{ q, want string }{
		"delete":                       {`DELETE FROM treasury_transfer_returns WHERE return_id = ` + id, "never deleted"},
		"change the reported payment":  {`UPDATE treasury_transfer_returns SET payment_id = 'other' WHERE return_id = ` + id, "never changes"},
		"change the source event":      {`UPDATE treasury_transfer_returns SET source_event_id = 'other' WHERE return_id = ` + id, "never changes"},
		"a return of an open transfer": {insert(open.TransferID, "pay-x", "REPORTED"), "only a COMPLETED transfer"},
		"another payment's return":     {insert(tr.TransferID, "pay-other", "REPORTED"), "the payment that settled"},
		"a second return of a payment": {insert(tr.TransferID, tr.SettlementPaymentID, "REPORTED"), "transfer_return_one_per_payment"},
		"a return that starts verified": {`INSERT INTO treasury_transfer_returns (tenant_id, legal_entity_id, transfer_id, payment_id, payment_generation, status,
			reported_payment_status, source_event_id, source_payload_hash, reported_at, returned_amount, currency_code, value_date, evidence_ref, reason,
			evidence_version, evidence_recorded_by, evidence_recorded_at, verified_by, verified_at, residual)
			SELECT t.tenant_id, a.legal_entity_id, t.transfer_id, t.settlement_payment_id, 1, 'VERIFIED', 'RETURNED', 'ev', 'h', now(), 1, 'USD', current_date, 'r', 'r',
			       1, 'a', now(), 'b', now(), 99
			FROM treasury_transfers t JOIN bank_accounts a ON a.bank_account_id = t.source_bank_account_id WHERE t.transfer_id = '` + tr.TransferID + `'`, "starts REPORTED without evidence"},
		"a return in another entity": {`INSERT INTO treasury_transfer_returns (tenant_id, legal_entity_id, transfer_id, payment_id, payment_generation,
			reported_payment_status, source_event_id, source_payload_hash, reported_at)
			SELECT t.tenant_id, 'another-entity', t.transfer_id, 'pay-new2', 1, 'RETURNED', 'ev', 'h', now()
			FROM treasury_transfers t WHERE t.transfer_id = '` + tr.TransferID + `'`, "tenant and paying entity"},
		"skip to reconciled":           {`UPDATE treasury_transfer_returns SET status = 'RECONCILED' WHERE return_id = ` + id, "cannot go from REPORTED to RECONCILED"},
		"verify as the recorder":       {`UPDATE treasury_transfer_returns SET status = 'VERIFIED', verified_by = 'ops-1', verified_at = now(), residual = 80 WHERE return_id = ` + id, "transfer_return_independent_verifier"},
		"verify without a verifier":    {`UPDATE treasury_transfer_returns SET status = 'VERIFIED', residual = 80 WHERE return_id = ` + id, "transfer_return_verified"},
		"verify without a residual":    {`UPDATE treasury_transfer_returns SET status = 'VERIFIED', verified_by = 'c', verified_at = now() WHERE return_id = ` + id, "less every verified return"},
		"a residual not derived":       {`UPDATE treasury_transfer_returns SET status = 'VERIFIED', verified_by = 'c', verified_at = now(), residual = 81 WHERE return_id = ` + id, "less every verified return"},
		"evidence without a version":   {`UPDATE treasury_transfer_returns SET returned_amount = 5 WHERE return_id = ` + id, "by raising its version by one"},
		"evidence in another currency": {`UPDATE treasury_transfer_returns SET currency_code = 'EUR', evidence_version = evidence_version + 1 WHERE return_id = ` + id, "its transfer's currency"},
		"evidence without a reference": {`UPDATE treasury_transfer_returns SET evidence_ref = '', evidence_version = evidence_version + 1 WHERE return_id = ` + id, "transfer_return_evidence_whole"},
		"dispute without a reason":     {`UPDATE treasury_transfer_returns SET status = 'DISPUTED' WHERE return_id = ` + id, "transfer_return_disputed"},
	} {
		if err := exec(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// The valid write is accepted: the refusals above are the rules.
	if err := exec(`UPDATE treasury_transfer_returns SET status = 'VERIFIED', verified_by = 'c', verified_at = now(), residual = 80 WHERE return_id = ` + id); err != nil {
		t.Fatalf("valid verification (control): %v", err)
	}
	for name, tc := range map[string]struct{ q, want string }{
		"evidence after verification": {`UPDATE treasury_transfer_returns SET returned_amount = 5, evidence_version = evidence_version + 1 WHERE return_id = ` + id, "only while REPORTED"},
		"verify twice":                {`UPDATE treasury_transfer_returns SET verified_by = 'd' WHERE return_id = ` + id, "recorded once"},
		"back to reported":            {`UPDATE treasury_transfer_returns SET status = 'REPORTED', verified_by = NULL, verified_at = NULL, residual = NULL WHERE return_id = ` + id, "cannot go from VERIFIED to REPORTED"},
	} {
		if err := exec(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	if err := exec(`UPDATE treasury_transfer_returns SET status = 'DISPUTED', dispute_reason = 'r', disputed_by = 'p', disputed_at = now() WHERE return_id = ` + id); err != nil {
		t.Fatalf("valid dispute (control): %v", err)
	}
	if err := exec(`UPDATE treasury_transfer_returns SET dispute_reason = 'other' WHERE return_id = ` + id); err == nil || !strings.Contains(err.Error(), "can no longer change") {
		t.Fatalf("change a disputed return: %v", err)
	}
	_ = ev
}

// Migration 000031 down is refused once a return is recorded; without one it reverts and applies again.
func TestTR05e_MigrationDownAndUp(t *testing.T) {
	tr05eReturned(t)
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000031_transfer_returns.down.sql"), read("000031_transfer_returns.up.sql")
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
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000031 down refused") {
		t.Fatalf("down with a return recorded: %v", err)
	}
	if err := run(`SET LOCAL session_replication_role = replica`, `DELETE FROM treasury_transfer_returns`, down, up); err != nil {
		t.Fatalf("down/up: %v", err)
	}
}

func tr05eEvents(t *testing.T, returnID, fact string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = $2`,
		returnID, "com.zoikosuite.treasury.transfer-return."+fact).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func tr05eInboxErrorCode(t *testing.T, tenant, eventID string) string {
	t.Helper()
	var code string
	if err := testStore.InTx(context.Background(), tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT COALESCE(last_error_code, '') FROM eventing_inbox WHERE tenant_id = $1 AND event_id = $2`, tenant, eventID).Scan(&code)
	}); err != nil {
		t.Fatal(err)
	}
	return code
}

// tr05eReportPayment delivers a BNK-07 state for the transfer's own source reference with an explicit payment id and
// time ("" leaves the time out).
func tr05eReportPayment(x *tr05, eventID, transferID, paymentID, status, updatedAt string) {
	x.t.Helper()
	state := map[string]any{"PaymentID": paymentID, "TenantID": x.tenantID, "LegalEntityID": "ent", "SourceReference": "treasury-transfer:" + transferID,
		"Status": status, "FinalitySource": "STATEMENT", "HasOpenConflict": false}
	if updatedAt != "" {
		state["UpdatedAt"] = updatedAt
	}
	data, _ := json.Marshal(state)
	ev, _ := json.Marshal(map[string]any{"id": eventID, "type": "com.zoikosuite.banking.payment-execution-state." + strings.ToLower(status),
		"tenantid": x.tenantID, "residencyregion": "uk", "classification": "confidential", "data": json.RawMessage(data)})
	if err := x.c.Handle(context.Background(), ev); err != nil {
		x.t.Fatal(err)
	}
}
