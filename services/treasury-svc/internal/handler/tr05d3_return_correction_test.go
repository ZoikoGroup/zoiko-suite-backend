package handler_test

// Tracker TR-05d3 (ZS-FIN-CTO-003 Q8-Q11): the HTTP side of a return's breakdown and correction. The rules the record
// keeps (gross = net + fee, two people, ids recorded once, reconciled only with the correction) are the store's and
// the database's; see internal/store/tr05d3_return_correction_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// entityAuthz allows everything except the entities it denies, and records each check.
type entityAuthz struct {
	deny   map[string]bool
	checks []string
}

func (a *entityAuthz) CheckAllowed(_ context.Context, principalID, legalEntityID, action string) error {
	a.checks = append(a.checks, principalID+"|"+legalEntityID+"|"+action)
	if a.deny[legalEntityID] {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// correctionStore is the TR-05d3 store: one return, and what each command was asked.
type correctionStore struct {
	transfer  *domain.TreasuryTransfer
	ret       *domain.TransferReturn
	err       error
	outcomes  []domain.ReturnCorrectionOutcome
	recorded  []domain.RecordReturnBreakdownParams
	verified  []domain.VerifyReturnBreakdownParams
	listed    []string
	listLimit int
}

func (s *correctionStore) RecordReturnBreakdown(_ context.Context, p domain.RecordReturnBreakdownParams) (*domain.TransferReturn, error) {
	s.recorded = append(s.recorded, p)
	if s.err != nil {
		return nil, s.err
	}
	return s.ret, nil
}

func (s *correctionStore) VerifyReturnBreakdown(_ context.Context, p domain.VerifyReturnBreakdownParams) (*domain.TransferReturn, error) {
	s.verified = append(s.verified, p)
	if s.err != nil {
		return nil, s.err
	}
	return s.ret, nil
}

func (s *correctionStore) GetTransferReturn(_ context.Context, tenantID, transferID, returnID string) (*domain.TreasuryTransfer, *domain.TransferReturn, error) {
	if s.err != nil {
		return nil, nil, s.err
	}
	if tenantID != "tenant-abc" || transferID != s.transfer.TransferID || returnID != s.ret.ReturnID {
		return nil, nil, domain.ErrTransferReturnNotFound
	}
	return s.transfer, s.ret, nil
}

func (s *correctionStore) RecordReturnCorrectionOutcome(_ context.Context, o domain.ReturnCorrectionOutcome) (*domain.TransferReturn, error) {
	s.outcomes = append(s.outcomes, o)
	out := *s.ret
	out.CorrectionJournalID, out.IntercompanyCorrectionID = o.CorrectionJournalID, o.IntercompanyCorrectionID
	out.CorrectionPendingReason, out.CorrectionPendingDetail = o.PendingReason, o.PendingDetail
	out.Status = domain.ReturnReconciled
	if o.PendingReason != "" {
		out.Status = domain.ReturnCorrectionPending
	}
	return &out, nil
}

func (s *correctionStore) ListReturnCorrections(_ context.Context, tenantID, legalEntityID string, limit int) ([]domain.TransferReturn, bool, error) {
	s.listed, s.listLimit = append(s.listed, tenantID+"|"+legalEntityID), limit
	if s.err != nil {
		return nil, false, s.err
	}
	return []domain.TransferReturn{*s.ret}, true, nil
}

// correctionClients are the downstream services: each answers its configured result and records the call.
type correctionClients struct {
	period       domain.PostingPeriod
	periodErr    error
	bySource     string
	bySourceErr  error
	journal      *domain.LedgerJournal
	journalErr   error
	postErr      error
	openErr      error
	legErr       error
	calls        []string
	posted       *domain.ReturnCorrectionPosting
	opened       []string
	legs         []string
	principals   map[string]bool
	periodEntity string

	// TR-05d4c: identity is ReturnCorrectionIdentity's answer ("" answers FORWARDED); postErrOnce fails only the
	// first posting; bySourceAfterPost is the journal general-ledger-svc holds once a post was tried.
	identity          string
	postErrOnce       bool
	bySourceAfterPost string
}

func (c *correctionClients) note(call, principal string) {
	c.calls = append(c.calls, call)
	if c.principals == nil {
		c.principals = map[string]bool{}
	}
	c.principals[principal] = true
}

func (c *correctionClients) ResolvePostingPeriod(_ context.Context, _, legalEntityID string, date time.Time) (domain.PostingPeriod, error) {
	c.calls = append(c.calls, "period:"+date.Format("2006-01-02"))
	c.periodEntity = legalEntityID
	return c.period, c.periodErr
}

func (c *correctionClients) FindReturnCorrectionJournal(_ context.Context, _, principalID, _, sourceEventID string) (string, bool, error) {
	c.note("by-source:"+sourceEventID, principalID)
	if c.bySourceAfterPost != "" && c.posted != nil {
		return c.bySourceAfterPost, true, c.bySourceErr
	}
	return c.bySource, c.bySource != "", c.bySourceErr
}

func (c *correctionClients) ReturnCorrectionIdentity(string) string {
	if c.identity == "" {
		return domain.CorrectionIdentityForwarded
	}
	return c.identity
}

func (c *correctionClients) GetLedgerJournal(_ context.Context, _, principalID, _, journalID string) (*domain.LedgerJournal, error) {
	c.note("journal:"+journalID, principalID)
	return c.journal, c.journalErr
}

func (c *correctionClients) PostReturnCorrection(_ context.Context, _, principalID, _ string, p *domain.ReturnCorrectionPosting) (string, error) {
	c.note("post", principalID)
	c.posted = p
	if c.postErr != nil {
		err := c.postErr
		if c.postErrOnce {
			c.postErr = nil
		}
		return "", err
	}
	return "j-corr", nil
}

func (c *correctionClients) OpenIntercompanyCorrection(_ context.Context, _, principalID, _, entryID, ref string, principal domain.Decimal, reason, evidenceRef string) (string, error) {
	c.note("ic-open", principalID)
	c.opened = []string{entryID, ref, string(principal), reason, evidenceRef}
	if c.openErr != nil {
		return "", c.openErr
	}
	return "ic-corr", nil
}

func (c *correctionClients) RecordIntercompanySourceLeg(_ context.Context, _, principalID, _, correctionID, journalID, evidenceRef string) error {
	c.note("ic-leg", principalID)
	c.legs = []string{correctionID, journalID, evidenceRef}
	return c.legErr
}

type tr05d3Fixture struct {
	s       *mockStore
	az      *entityAuthz
	rs      *correctionStore
	c       *correctionClients
	r       http.Handler
	release func()
}

// tr05d3Setup is a COMPLETED 1000 USD cross-entity transfer from ent-a to ent-b whose verified return is 400 gross,
// 390 credited, 10 withheld and borne by the payer (the directive's example).
func tr05d3Setup(t *testing.T, wired bool) *tr05d3Fixture {
	t.Helper()
	s := newMockStore()
	s.bankAccounts["src"] = &domain.BankAccount{BankAccountID: "src", TenantID: "tenant-abc", LegalEntityID: "ent-a", CurrencyCode: "USD", AccountStatus: domain.BankAccountActive}
	s.bankAccounts["tgt"] = &domain.BankAccount{BankAccountID: "tgt", TenantID: "tenant-abc", LegalEntityID: "ent-b", CurrencyCode: "USD", AccountStatus: domain.BankAccountActive}
	settled := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	tr := &domain.TreasuryTransfer{TransferID: "tr-1", TenantID: "tenant-abc", SourceBankAccountID: "src", TargetBankAccountID: "tgt",
		Amount: "1000", CurrencyCode: "USD", Status: domain.TransferCompleted, SettledAt: &settled, SettlementPaymentID: "pay-1",
		IsCrossEntity: true, SourceJournalID: "j-orig", IntercompanyEntryID: "ic-1"}
	s.transfers["tr-1"] = tr
	v := "checker-2"
	ret := &domain.TransferReturn{ReturnID: "ret-1", TransferID: "tr-1", TenantID: "tenant-abc", LegalEntityID: "ent-a", Status: domain.ReturnVerified,
		ReturnedAmount: "400", CurrencyCode: "USD", ValueDate: "2026-12-20", EvidenceRef: "stmt-7", Reason: "account closed", VerifiedBy: &v,
		NetCreditedAmount: "390", FeeWithheldAmount: "10", FeeBearer: domain.FeeBearerPayer, BreakdownEvidenceRef: "stmt-7",
		BreakdownVersion: 1, BreakdownRecordedBy: "ops-1", BreakdownVerifiedBy: &v}
	f := &tr05d3Fixture{s: s, az: &entityAuthz{deny: map[string]bool{}}, rs: &correctionStore{transfer: tr, ret: ret},
		c: &correctionClients{period: domain.PostingPeriod{Key: "2026-12", Date: "2026-12-20", PostingAllowed: true, State: "OPEN"},
			journal: &domain.LedgerJournal{JournalID: "j-orig", TenantID: "tenant-abc", LegalEntityID: "ent-a", Status: "FINALIZED", CurrencyCode: "USD",
				Lines: []domain.LedgerJournalLine{{JournalLineID: "l-cash", DebitAmount: "0", CreditAmount: "1000"},
					{JournalLineID: "l-recv", DebitAmount: "1000", CreditAmount: "0"}}}}}
	h := newTestHandler(s, f.az, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), realISOMinorUnits())
	if wired {
		h = h.WithReturnCorrections(f.rs, f.c)
	}
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	f.r = r
	return f
}

func (f *tr05d3Fixture) correct(t *testing.T) (int, domain.TransferReturn, string) {
	t.Helper()
	rr := doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-1/correct", nil, "controller-1")
	var out domain.TransferReturn
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return rr.Code, out, rr.Body.String()
}

func TestTR05d3_TheDirectiveExampleIsCorrectedAndReconciled(t *testing.T) {
	f := tr05d3Setup(t, true)
	code, out, body := f.correct(t)
	if code != http.StatusOK || out.Status != domain.ReturnReconciled || out.CorrectionJournalID != "j-corr" || out.IntercompanyCorrectionID != "ic-corr" {
		t.Fatalf("%d %s", code, body)
	}
	if got := strings.Join(f.c.calls, ","); got != "journal:j-orig,period:2026-12-20,post,ic-open,ic-leg" {
		t.Fatalf("calls %s", got)
	}
	p := f.c.posted
	if p.LegalEntityID != "ent-a" || p.Period.Key != "2026-12" || p.CorrectionType != domain.CorrectionTypeAdjustment || p.SourceEventID != "treasury-return:ret-1" ||
		fmt.Sprint(p.Lines) != fmt.Sprint([]domain.ReturnCorrectionLine{
			{CorrectsLineID: "l-cash", DebitAmount: "390"},
			{CorrectsLineID: "l-cash", MappingKey: domain.ReturnFeeMappingKey, DebitAmount: "10"},
			{CorrectsLineID: "l-recv", CreditAmount: "400"}}) {
		t.Fatalf("posting %+v", p)
	}
	// The intercompany correction is of the gross principal, under the same identity; its source leg is the journal.
	if f.c.opened[0] != "ic-1" || f.c.opened[1] != "treasury-return:ret-1" || f.c.opened[2] != "400" || f.c.opened[4] != "stmt-7" ||
		fmt.Sprint(f.c.legs) != "[ic-corr j-corr stmt-7]" {
		t.Fatalf("opened %v legs %v", f.c.opened, f.c.legs)
	}
	o := f.rs.outcomes[0]
	if o.PendingReason != "" || o.ActorPrincipalID != "controller-1" || o.TenantID != "tenant-abc" || o.CorrectionJournalID != "j-corr" {
		t.Fatalf("outcome %+v", o)
	}
	// Interim identity: the caller's principal is the one forwarded; the period is the paying entity's.
	if len(f.c.principals) != 1 || !f.c.principals["controller-1"] || f.c.periodEntity != "ent-a" {
		t.Fatalf("principals %v period entity %s", f.c.principals, f.c.periodEntity)
	}
	// One permission, on the paying entity only.
	if fmt.Sprint(f.az.checks) != "[controller-1|ent-a|TREASURY_RETURN_CORRECT]" {
		t.Fatalf("checks %v", f.az.checks)
	}
}

func TestTR05d3_OnlyThePayingEntityIsAuthorized(t *testing.T) {
	f := tr05d3Setup(t, true)
	f.az.deny["ent-b"] = true
	if code, _, body := f.correct(t); code != http.StatusOK {
		t.Fatalf("receiver denied, payer allowed: %d %s", code, body)
	}
	f = tr05d3Setup(t, true)
	f.az.deny["ent-a"] = true
	if code, _, _ := f.correct(t); code != http.StatusForbidden || len(f.c.calls) != 0 || len(f.rs.outcomes) != 0 {
		t.Fatalf("payer denied: %d calls %v", code, f.c.calls)
	}
}

func TestTR05d3_WhatStopsACorrectionLeavesItPending(t *testing.T) {
	for name, tc := range map[string]struct {
		setup     func(f *tr05d3Fixture)
		reason    string
		calls     string
		journal   string
		icID      string
		inDetail  string
		postCalls int
	}{
		"breakdown missing": {func(f *tr05d3Fixture) { f.rs.ret.NetCreditedAmount, f.rs.ret.BreakdownVerifiedBy = "", nil },
			domain.PendingBreakdownMissing, "", "", "", "net amount", 0},
		"receiver bears the fee": {func(f *tr05d3Fixture) { f.rs.ret.FeeBearer = domain.FeeBearerReceiver },
			domain.PendingFeeBearerUnsupported, "", "", "", "RECEIVER", 0},
		"no original journal": {func(f *tr05d3Fixture) { f.rs.transfer.SourceJournalID = "" },
			domain.PendingNoOriginalJournal, "", "", "", "", 0},
		"journal not found": {func(f *tr05d3Fixture) { f.c.journal, f.c.journalErr = nil, domain.ErrLedgerJournalNotFound },
			domain.PendingOriginalUnrecognised, "journal:j-orig", "", "", "", 0},
		"original not the pair": {func(f *tr05d3Fixture) { f.c.journal.Lines = f.c.journal.Lines[:1] },
			domain.PendingOriginalUnrecognised, "journal:j-orig,period:2026-12-20", "", "", "", 0},
		"GL down reading the original": {func(f *tr05d3Fixture) { f.c.journal, f.c.journalErr = nil, domain.ErrGLServiceUnavailable },
			domain.PendingGLUnavailable, "journal:j-orig", "", "", "", 0},
		"period closed": {func(f *tr05d3Fixture) {
			f.c.period = domain.PostingPeriod{Key: "2026-12", Date: "2026-12-20", PostingAllowed: false, State: "CLOSED", Reason: "closed by controller"}
		}, domain.PendingPeriodClosed, "journal:j-orig,period:2026-12-20,by-source:treasury-return:ret-1", "", "", "CLOSED", 0},
		"no period covers the date": {func(f *tr05d3Fixture) { f.c.periodErr = fmt.Errorf("%w: none", domain.ErrAccountingPeriodNotOpen) },
			domain.PendingPeriodClosed, "journal:j-orig,period:2026-12-20,by-source:treasury-return:ret-1", "", "", "", 0},
		"period service down": {func(f *tr05d3Fixture) { f.c.periodErr = domain.ErrAccountingPeriodUnavailable },
			domain.PendingPeriodUnavailable, "journal:j-orig,period:2026-12-20", "", "", "", 0},
		"period closed, lookup down": {func(f *tr05d3Fixture) {
			f.c.periodErr, f.c.bySourceErr = domain.ErrAccountingPeriodNotOpen, domain.ErrGLServiceUnavailable
		}, domain.PendingGLUnavailable, "journal:j-orig,period:2026-12-20,by-source:treasury-return:ret-1", "", "", "", 0},
		"GL refuses the period at posting": {func(f *tr05d3Fixture) {
			f.c.postErr = fmt.Errorf("%w: period_locked", domain.ErrAccountingPeriodNotOpen)
		},
			domain.PendingPeriodClosed, "journal:j-orig,period:2026-12-20,post", "", "", "period_locked", 1},
		"fee mapping missing": {func(f *tr05d3Fixture) { f.c.postErr = fmt.Errorf("%w: fee", domain.ErrLedgerMappingMissing) },
			domain.PendingMappingMissing, "journal:j-orig,period:2026-12-20,post", "", "", "", 1},
		"GL refuses": {func(f *tr05d3Fixture) {
			f.c.postErr = fmt.Errorf("%w: 422 correction_date_before_original", domain.ErrLedgerRefused)
		},
			domain.PendingGLRefused, "journal:j-orig,period:2026-12-20,post", "", "", "correction_date_before_original", 1},
		"GL down posting": {func(f *tr05d3Fixture) { f.c.postErr = domain.ErrGLServiceUnavailable },
			domain.PendingGLUnavailable, "journal:j-orig,period:2026-12-20,post", "", "", "", 1},
		"IC down opening": {func(f *tr05d3Fixture) { f.c.openErr = domain.ErrIntercompanyServiceUnavailable },
			domain.PendingICUnavailable, "journal:j-orig,period:2026-12-20,post,ic-open", "j-corr", "", "", 1},
		"IC refuses the correction": {func(f *tr05d3Fixture) {
			f.c.openErr = fmt.Errorf("%w: 422 correction_exceeds_principal", domain.ErrIntercompanyRefused)
		},
			domain.PendingICRefused, "journal:j-orig,period:2026-12-20,post,ic-open", "j-corr", "", "exceeds", 1},
		"IC refuses the leg": {func(f *tr05d3Fixture) {
			f.c.legErr = fmt.Errorf("%w: 422 correction_journal_invalid", domain.ErrIntercompanyRefused)
		},
			domain.PendingICRefused, "journal:j-orig,period:2026-12-20,post,ic-open,ic-leg", "j-corr", "ic-corr", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := tr05d3Setup(t, true)
			tc.setup(f)
			code, out, body := f.correct(t)
			if code != http.StatusOK || out.Status != domain.ReturnCorrectionPending || out.CorrectionPendingReason != tc.reason {
				t.Fatalf("%d %s, want pending %s", code, body, tc.reason)
			}
			o := f.rs.outcomes[0]
			if got := strings.Join(f.c.calls, ","); got != tc.calls {
				t.Fatalf("calls %q, want %q", got, tc.calls)
			}
			if o.CorrectionJournalID != tc.journal || o.IntercompanyCorrectionID != tc.icID || o.PendingDetail == "" || !strings.Contains(o.PendingDetail, tc.inDetail) {
				t.Fatalf("outcome %+v", o)
			}
		})
	}
}

func TestTR05d3_ARetryResumesWhereTheLastAttemptStopped(t *testing.T) {
	// The journal is recorded: general-ledger-svc is not asked again.
	f := tr05d3Setup(t, true)
	f.rs.ret.Status, f.rs.ret.CorrectionJournalID, f.rs.ret.CorrectionPendingReason = domain.ReturnCorrectionPending, "j-corr", domain.PendingICUnavailable
	if code, out, body := f.correct(t); code != http.StatusOK || out.Status != domain.ReturnReconciled {
		t.Fatalf("%d %s", code, body)
	}
	if got := strings.Join(f.c.calls, ","); got != "ic-open,ic-leg" || f.c.legs[1] != "j-corr" {
		t.Fatalf("calls %s legs %v", got, f.c.legs)
	}
	// Both recorded: only the leg is recorded again (idempotent downstream).
	f = tr05d3Setup(t, true)
	f.rs.ret.Status, f.rs.ret.CorrectionJournalID, f.rs.ret.IntercompanyCorrectionID = domain.ReturnCorrectionPending, "j-corr", "ic-corr"
	f.rs.ret.CorrectionPendingReason = domain.PendingICRefused
	if code, _, body := f.correct(t); code != http.StatusOK || strings.Join(f.c.calls, ",") != "ic-leg" {
		t.Fatalf("%d %s calls %v", code, body, f.c.calls)
	}
	// Posted, then the period closed before it was recorded here: the posted correction is found, never another.
	f = tr05d3Setup(t, true)
	f.c.period.PostingAllowed, f.c.bySource = false, "j-earlier"
	if code, out, body := f.correct(t); code != http.StatusOK || out.Status != domain.ReturnReconciled || out.CorrectionJournalID != "j-earlier" || f.c.posted != nil {
		t.Fatalf("%d %s posted %v", code, body, f.c.posted)
	}
}

func TestTR05d3_ASameEntityReturnHasNoJournalToCorrect(t *testing.T) {
	f := tr05d3Setup(t, true)
	f.rs.transfer.IsCrossEntity, f.rs.transfer.SourceJournalID, f.rs.transfer.IntercompanyEntryID = false, "", ""
	f.s.bankAccounts["tgt"].LegalEntityID = "ent-a"
	f.rs.ret.ReturnedAmount, f.rs.ret.NetCreditedAmount, f.rs.ret.FeeWithheldAmount, f.rs.ret.FeeBearer = "400", "400", "0", ""
	if code, out, body := f.correct(t); code != http.StatusOK || out.Status != domain.ReturnReconciled || len(f.c.calls) != 0 || out.CorrectionJournalID != "" {
		t.Fatalf("no fee: %d %s calls %v", code, body, f.c.calls)
	}
	f.rs.ret.NetCreditedAmount, f.rs.ret.FeeWithheldAmount, f.rs.ret.FeeBearer = "390", "10", domain.FeeBearerPayer
	if code, out, _ := f.correct(t); code != http.StatusOK || out.CorrectionPendingReason != domain.PendingFeeWithoutJournal || len(f.c.calls) != 0 {
		t.Fatalf("with a fee: %d %+v", code, out)
	}
}

func TestTR05d3_OnlyAVerifiedOrPendingReturnIsCorrected(t *testing.T) {
	f := tr05d3Setup(t, true)
	f.rs.ret.Status = domain.ReturnReconciled
	if code, out, _ := f.correct(t); code != http.StatusOK || out.Status != domain.ReturnReconciled || len(f.rs.outcomes) != 0 || len(f.c.calls) != 0 {
		t.Fatalf("reconciled replay: %d %+v", code, out)
	}
	for _, s := range []string{domain.ReturnReported, domain.ReturnDisputed} {
		f := tr05d3Setup(t, true)
		f.rs.ret.Status = s
		if code, _, body := f.correct(t); code != http.StatusConflict || !strings.Contains(body, "invalid_transition") || len(f.rs.outcomes) != 0 {
			t.Fatalf("%s: %d %s", s, code, body)
		}
	}
	f = tr05d3Setup(t, false)
	if code, _, body := f.correct(t); code != http.StatusServiceUnavailable || !strings.Contains(body, "return_corrections_unavailable") {
		t.Fatalf("not configured: %d %s", code, body)
	}
	f = tr05d3Setup(t, true)
	f.rs.err = domain.ErrTransferReturnNotFound
	if code, _, body := f.correct(t); code != http.StatusNotFound || !strings.Contains(body, "transfer_return_not_found") {
		t.Fatalf("not found: %d %s", code, body)
	}
	rr := doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-missing/returns/ret-1/correct", nil, "controller-1")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown transfer: %d %s", rr.Code, rr.Body.String())
	}
	rr = doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-1/correct", nil, "")
	if rr.Code != http.StatusUnauthorized && rr.Code != http.StatusBadRequest {
		t.Fatalf("no principal: %d", rr.Code)
	}
}

func TestTR05d3_TheBreakdownIsRecordedAndVerified(t *testing.T) {
	f := tr05d3Setup(t, true)
	body := map[string]any{"net_credited_amount": "390.00", "fee_withheld_amount": json.Number("10"), "fee_bearer": "payer", "evidence_ref": "advice-9"}
	rr := doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-1/breakdown", body, "ops-2")
	if rr.Code != http.StatusOK {
		t.Fatalf("record: %d %s", rr.Code, rr.Body.String())
	}
	p := f.rs.recorded[0]
	if p.TenantID != "tenant-abc" || p.TransferID != "tr-1" || p.ReturnID != "ret-1" || p.ActorPrincipalID != "ops-2" ||
		p.Breakdown.NetCreditedAmount != "390" || p.Breakdown.FeeWithheldAmount != "10" || p.Breakdown.FeeBearer != "payer" || p.Breakdown.EvidenceRef != "advice-9" {
		t.Fatalf("params %+v", p)
	}
	rr = doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-1/breakdown/verify", map[string]any{"breakdown_version": 2}, "checker-3")
	if rr.Code != http.StatusOK || f.rs.verified[0].BreakdownVersion != 2 || f.rs.verified[0].ActorPrincipalID != "checker-3" {
		t.Fatalf("verify: %d %s %+v", rr.Code, rr.Body.String(), f.rs.verified)
	}
	// Both under the resolve permission, on both entities, as the return's evidence is.
	for _, c := range f.az.checks {
		if !strings.HasSuffix(c, "|TREASURY_TRANSFER_RESOLVE") {
			t.Fatalf("checks %v", f.az.checks)
		}
	}
	for name, tc := range map[string]struct {
		path string
		body any
		want string
	}{
		"no fee stated":           {"breakdown", map[string]any{"net_credited_amount": "390", "evidence_ref": "a"}, "fee_withheld_amount is required"},
		"no net":                  {"breakdown", map[string]any{"fee_withheld_amount": "10", "evidence_ref": "a"}, "net_credited_amount"},
		"negative fee":            {"breakdown", map[string]any{"net_credited_amount": "390", "fee_withheld_amount": "-1", "evidence_ref": "a"}, "fee_withheld_amount"},
		"cents beyond USD":        {"breakdown", map[string]any{"net_credited_amount": "389.995", "fee_withheld_amount": "10.005", "evidence_ref": "a"}, "invalid_amount"},
		"a fee beyond USD":        {"breakdown", map[string]any{"net_credited_amount": "390", "fee_withheld_amount": "10.001", "evidence_ref": "a"}, "invalid_amount"},
		"not json":                {"breakdown", "x", "invalid_json"},
		"verify without version":  {"breakdown/verify", map[string]any{}, "breakdown_version"},
		"verify with version 0":   {"breakdown/verify", map[string]any{"breakdown_version": 0}, "breakdown_version"},
		"evidence, half a split":  {"evidence", map[string]any{"returned_amount": "400", "currency_code": "USD", "value_date": "2026-12-20", "evidence_ref": "s", "reason": "r", "net_credited_amount": "390"}, "fee_withheld_amount is required"},
		"evidence, only a bearer": {"evidence", map[string]any{"returned_amount": "400", "currency_code": "USD", "value_date": "2026-12-20", "evidence_ref": "s", "reason": "r", "fee_bearer": "PAYER"}, "net_credited_amount"},
	} {
		f := tr05d3Setup(t, true)
		rr := doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-1/"+tc.path, tc.body, "ops-2")
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), tc.want) || len(f.rs.recorded)+len(f.rs.verified)+len(f.s.ret.evidence) != 0 {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body.String())
		}
	}
	// The evidence path carries a whole breakdown to the store.
	f = tr05d3Setup(t, true)
	rr = doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-1/evidence", map[string]any{"returned_amount": "400",
		"currency_code": "USD", "value_date": "2026-12-20", "evidence_ref": "s", "reason": "r", "net_credited_amount": "400", "fee_withheld_amount": "0"}, "ops-2")
	if rr.Code != http.StatusOK || f.s.ret.evidence[0].Breakdown == nil || f.s.ret.evidence[0].Breakdown.FeeWithheldAmount != "0" {
		t.Fatalf("evidence with breakdown: %d %s", rr.Code, rr.Body.String())
	}
	rr = doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-1/evidence", map[string]any{"returned_amount": "400",
		"currency_code": "USD", "value_date": "2026-12-20", "evidence_ref": "s", "reason": "r"}, "ops-2")
	if rr.Code != http.StatusOK || f.s.ret.evidence[1].Breakdown != nil {
		t.Fatalf("evidence without breakdown: %d %s", rr.Code, rr.Body.String())
	}
}

func TestTR05d3_EveryRefusalIsMapped(t *testing.T) {
	for err, want := range map[error]struct {
		code int
		name string
	}{
		fmt.Errorf("%w: x", domain.ErrInvalidReturnBreakdown):   {http.StatusBadRequest, "invalid_return_breakdown"},
		fmt.Errorf("%w: x", domain.ErrReturnBreakdownMismatch):  {http.StatusUnprocessableEntity, "breakdown_mismatch"},
		fmt.Errorf("%w: x", domain.ErrReturnBreakdownChanged):   {http.StatusConflict, "breakdown_changed"},
		domain.ErrReturnSelfVerification:                        {http.StatusForbidden, "self_verification_forbidden"},
		fmt.Errorf("%w: x", domain.ErrInvalidReturnTransition):  {http.StatusConflict, "invalid_transition"},
		fmt.Errorf("%w: x", domain.ErrReturnCorrectionConflict): {http.StatusConflict, "correction_conflict"},
		errors.New("database down"):                             {http.StatusServiceUnavailable, "store_error"},
	} {
		f := tr05d3Setup(t, true)
		f.rs.err = err
		rr := doTransferJSONRequest(t, f.r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-1/breakdown/verify", map[string]any{"breakdown_version": 1}, "c")
		if rr.Code != want.code || !strings.Contains(rr.Body.String(), want.name) {
			t.Errorf("%v: %d %s", err, rr.Code, rr.Body.String())
		}
	}
}

func TestTR05d3_TheRecoveryQueueIsPerPayingEntity(t *testing.T) {
	f := tr05d3Setup(t, true)
	rr := doTransferJSONRequest(t, f.r, http.MethodGet, "/v1/treasury/return-corrections?legal_entity_id=ent-a&limit=5", nil, "viewer-1")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"truncated":true`) || fmt.Sprint(f.rs.listed) != "[tenant-abc|ent-a]" || f.rs.listLimit != 5 {
		t.Fatalf("%d %s %v", rr.Code, rr.Body.String(), f.rs.listed)
	}
	if fmt.Sprint(f.az.checks) != "[viewer-1|ent-a|TREASURY_POSITIONS_VIEW]" {
		t.Fatalf("checks %v", f.az.checks)
	}
	doTransferJSONRequest(t, f.r, http.MethodGet, "/v1/treasury/return-corrections?legal_entity_id=ent-a", nil, "viewer-1")
	if f.rs.listLimit != 200 {
		t.Fatalf("default limit %d", f.rs.listLimit)
	}
	for q, want := range map[string]int{
		"":                                  http.StatusBadRequest,
		"?legal_entity_id=%20":              http.StatusBadRequest,
		"?legal_entity_id=ent-a&limit=0":    http.StatusBadRequest,
		"?legal_entity_id=ent-a&limit=x":    http.StatusBadRequest,
		"?legal_entity_id=ent-a&limit=1001": http.StatusBadRequest,
		"?legal_entity_id=ent-a&limit=1000": http.StatusOK,
	} {
		if rr := doTransferJSONRequest(t, f.r, http.MethodGet, "/v1/treasury/return-corrections"+q, nil, "viewer-1"); rr.Code != want {
			t.Errorf("%q: %d %s", q, rr.Code, rr.Body.String())
		}
	}
	f.az.deny["ent-a"] = true
	if rr := doTransferJSONRequest(t, f.r, http.MethodGet, "/v1/treasury/return-corrections?legal_entity_id=ent-a", nil, "viewer-1"); rr.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", rr.Code)
	}
}
