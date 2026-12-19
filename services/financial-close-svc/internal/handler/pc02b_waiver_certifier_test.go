package handler_test

// Tracker PC-02b (CTO directive ZS-FIN-CTO-002 C1(a), financial-close B43): the close certifier differs from "anybody
// approving relied-upon exclusion or checklist removal". The waivers a close relies on are the bank accounts its
// checklist excludes (in scope, so a reconciliation would otherwise be required) and the subledger controls removed
// from its checklist and not required again. Whoever approved one cannot certify that close; a waiver whose approver
// is not on record refuses the close (fail closed).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/handler"
	"zoiko.io/financial-close-svc/internal/middleware"
)

var pc02bPetty = func() domain.BankAccountRef {
	p := barclays
	p.BankAccountID, p.AccountName = "acct-petty", "Petty cash"
	return p
}()

func pc02bExclusion(s *stubStore, id, account, approver string) {
	s.closeRequirements = append(s.closeRequirements, &domain.CloseRequirement{RequirementID: id, TenantID: testTenantID,
		LegalEntityID: "le-1", Kind: domain.CloseRequirementBankAccountExclusion, BankAccountID: account,
		Reason: "float under £200", CreatedByPrincipalID: approver})
}

// pc02bRemoved records a subledger control that was required and then removed by remover at at.
func pc02bRemoved(s *stubStore, subledger, book, remover string, at time.Time) *domain.CloseRequirement {
	cr := requireControl(s, subledger, book)
	cr.RequirementID = fmt.Sprintf("%s-%s-removed-%d", subledger, book, at.Unix())
	cr.RemovedAt, cr.RemovedByPrincipalID, cr.RemovalReason = &at, remover, "no stock held since September"
	return cr
}

// pc02bClients: Barclays is reconciled, petty cash is in scope and has no reconciliation (only an exclusion lets it pass).
func pc02bClients() *stubClients {
	return &stubClients{bankAccounts: []domain.BankAccountRef{barclays, pc02bPetty},
		bankRecon: []domain.BankAccountReconStatus{certified("acct-barclays", "2026-10-30")}}
}

func pc02bLockAs(s *stubStore, cl *stubClients, principal string) (int, string) {
	rr := doReq(newGatedRouter(s, &stubAuthZ{}, cl), http.MethodPost, "/v1/close/periods/fp-oct/lock", nil, principal)
	return rr.Code, rr.Body.String()
}

func pc02bRequireRefused(t *testing.T, s *stubStore, code int, body string, wantCode int, wantError string, mentions ...string) {
	t.Helper()
	if code != wantCode || !strings.Contains(body, wantError) {
		t.Fatalf("got %d %s; want %d %s", code, body, wantCode, wantError)
	}
	for _, m := range mentions {
		if !strings.Contains(body, m) {
			t.Fatalf("the refusal does not name %q: %s", m, body)
		}
	}
	if s.periods["fp-oct"].CloseStatus != domain.PeriodCloseReview || len(s.evidence) != 0 {
		t.Fatalf("a refused close moved the period (%s) or wrote evidence (%d)", s.periods["fp-oct"].CloseStatus, len(s.evidence))
	}
}

// The person who excluded a bank account the close waives cannot certify the close; anyone else can.
func TestPC02b_TheExclusionApproverCannotCertify(t *testing.T) {
	s := octoberStore()
	bothMatched(s)
	pc02bExclusion(s, "ex-petty", "acct-petty", "controller-1")
	code, body := pc02bLockAs(s, pc02bClients(), "controller-1")
	pc02bRequireRefused(t, s, code, body, http.StatusForbidden, "certifier_approved_waiver", "ex-petty")

	if code, body := pc02bLockAs(s, pc02bClients(), "controller-2"); code != http.StatusOK {
		t.Fatalf("an independent certifier must close: %d %s", code, body)
	}
	var rel domain.CloseReliance
	if err := json.Unmarshal([]byte(s.evidence[0].RelianceManifest), &rel); err != nil {
		t.Fatal(err)
	}
	if len(rel.ExcludedBankAccounts) != 1 || rel.ExcludedBankAccounts[0].ApprovedByPrincipalID != "controller-1" {
		t.Fatalf("the signed reliance must name the exclusion's approver: %+v", rel.ExcludedBankAccounts)
	}
}

// An exclusion the close does not rely on (the account is out of scope, or the bank gate is off) bars nobody.
func TestPC02b_AnExclusionTheCloseDoesNotRelyOnBarsNobody(t *testing.T) {
	s := octoberStore()
	bothMatched(s)
	pc02bExclusion(s, "ex-petty", "acct-petty", "controller-1")
	closed := pc02bPetty
	closed.AccountStatus = "CLOSED"
	cl := &stubClients{bankAccounts: []domain.BankAccountRef{barclays, closed},
		bankRecon: []domain.BankAccountReconStatus{certified("acct-barclays", "2026-10-30")}}
	if code, body := pc02bLockAs(s, cl, "controller-1"); code != http.StatusOK {
		t.Fatalf("an exclusion of a closed account waives nothing: %d %s", code, body)
	}

	s2 := octoberStore()
	bothMatched(s2)
	pc02bExclusion(s2, "ex-petty", "acct-petty", "controller-1")
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(s2, &stubAuthZ{}, pc02bClients(), testSigningKey, zap.NewNop()).SetBankReconciliationGate(false, 4))
	if rr := doReq(r, http.MethodPost, "/v1/close/periods/fp-oct/lock", nil, "controller-1"); rr.Code != http.StatusOK {
		t.Fatalf("bank gate off: the checklist's exclusions are not relied on: %d %s", rr.Code, rr.Body.String())
	}
}

// The person who removed a subledger control the close no longer requires cannot certify it; the signed reliance names
// the removal and its remover.
func TestPC02b_TheRemoverOfAControlCannotCertify(t *testing.T) {
	s := octoberStore()
	bothMatched(s)
	removed := pc02bRemoved(s, "STOCK_COUNT", "", "controller-1", time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC))
	code, body := pc02bLockAs(s, &stubClients{}, "controller-1")
	pc02bRequireRefused(t, s, code, body, http.StatusForbidden, "certifier_approved_waiver", removed.RequirementID)

	if code, body := pc02bLockAs(s, &stubClients{}, "controller-2"); code != http.StatusOK {
		t.Fatalf("an independent certifier must close: %d %s", code, body)
	}
	var rel domain.CloseReliance
	if err := json.Unmarshal([]byte(s.evidence[0].RelianceManifest), &rel); err != nil {
		t.Fatal(err)
	}
	if len(rel.RemovedSubledgerControls) != 1 || rel.RemovedSubledgerControls[0].RequirementID != removed.RequirementID ||
		rel.RemovedSubledgerControls[0].RemovedByPrincipalID != "controller-1" || rel.RemovedSubledgerControls[0].Subledger != "STOCK_COUNT" {
		t.Fatalf("the signed reliance must name the removal: %+v", rel.RemovedSubledgerControls)
	}
}

// A removal undone (the same control required again) is no longer relied on; a removal of the same subledger for
// another book is a different control.
func TestPC02b_ARemovalRequiredAgainIsNotAWaiver(t *testing.T) {
	at := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	s := octoberStore()
	bothMatched(s)
	pc02bRemoved(s, "ASSETS", "STATUTORY", "controller-1", time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
	requireControl(s, "ASSETS", "STATUTORY")
	s.controlRuns = append(s.controlRuns, bookRun("ASSETS", "STATUTORY", "MATCHED", at, 90000, 90000))
	if code, body := pc02bLockAs(s, &stubClients{}, "controller-1"); code != http.StatusOK {
		t.Fatalf("a removal undone waives nothing: %d %s", code, body)
	}

	s2 := octoberStore()
	bothMatched(s2)
	removed := pc02bRemoved(s2, "ASSETS", "STATUTORY", "controller-1", time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
	requireControl(s2, "ASSETS", "TAX")
	s2.controlRuns = append(s2.controlRuns, bookRun("ASSETS", "TAX", "MATCHED", at, 90000, 90000))
	code, body := pc02bLockAs(s2, &stubClients{}, "controller-1")
	pc02bRequireRefused(t, s2, code, body, http.StatusForbidden, "certifier_approved_waiver", removed.RequirementID)
}

// Only the removal in force counts: a control removed, required again and removed by someone else bars the second
// remover, not the first.
func TestPC02b_OnlyTheRemovalInForceCounts(t *testing.T) {
	s := octoberStore()
	bothMatched(s)
	pc02bRemoved(s, "STOCK_COUNT", "", "controller-1", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	latest := pc02bRemoved(s, "STOCK_COUNT", "", "controller-2", time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC))
	code, body := pc02bLockAs(s, &stubClients{}, "controller-2")
	pc02bRequireRefused(t, s, code, body, http.StatusForbidden, "certifier_approved_waiver", latest.RequirementID)
	if code, body := pc02bLockAs(s, &stubClients{}, "controller-1"); code != http.StatusOK {
		t.Fatalf("the earlier, superseded removal bars nobody: %d %s", code, body)
	}
}

// With the subledger gate off the checklist's controls are not relied on, so neither are their removals.
func TestPC02b_SubledgerGateOffReliesOnNoRemoval(t *testing.T) {
	s := octoberStore()
	pc02bRemoved(s, "STOCK_COUNT", "", "controller-1", time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC))
	if rr := doReq(newRouter(s, &stubAuthZ{}, &stubClients{}), http.MethodPost, "/v1/close/periods/fp-oct/lock", nil, "controller-1"); rr.Code != http.StatusOK {
		t.Fatalf("subledger gate off: %d %s", rr.Code, rr.Body.String())
	}
}

// Fail closed: a waiver whose approver is not on record refuses the close (409), whoever certifies.
func TestPC02b_AWaiverWithNoRecordedApproverRefusesTheClose(t *testing.T) {
	s := octoberStore()
	bothMatched(s)
	pc02bExclusion(s, "ex-petty", "acct-petty", "  ")
	code, body := pc02bLockAs(s, pc02bClients(), "controller-2")
	pc02bRequireRefused(t, s, code, body, http.StatusConflict, "preparer_not_recorded", "ex-petty")

	s2 := octoberStore()
	bothMatched(s2)
	removed := pc02bRemoved(s2, "STOCK_COUNT", "", "", time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC))
	code, body = pc02bLockAs(s2, &stubClients{}, "controller-2")
	pc02bRequireRefused(t, s2, code, body, http.StatusConflict, "preparer_not_recorded", removed.RequirementID)
}

// Failure and recovery: when the removed controls cannot be read the close fails closed (503) and nothing moves; once
// the store answers, the same close succeeds.
func TestPC02b_AnUnreadableRemovalHistoryFailsClosed(t *testing.T) {
	s := octoberStore()
	bothMatched(s)
	s.listRemovedErr = domain.ErrStoreUnavailable
	code, body := pc02bLockAs(s, &stubClients{}, "controller-1")
	pc02bRequireRefused(t, s, code, body, http.StatusServiceUnavailable, "close checklist")
	s.listRemovedErr = nil
	if code, body := pc02bLockAs(s, &stubClients{}, "controller-1"); code != http.StatusOK {
		t.Fatalf("recovery: %d %s", code, body)
	}
}

// A reclose is a certification too: the waiver's approver cannot reclose.
func TestPC02b_TheWaiverApproverCannotReclose(t *testing.T) {
	s, cl := pc02Reopened(t, "accountant-2", "controller-3")
	cl.bankAccounts = append(cl.bankAccounts, pc02bPetty)
	s.closeRequirements = append(s.closeRequirements, &domain.CloseRequirement{RequirementID: "ex-petty", TenantID: testTenantID,
		LegalEntityID: "le-1", Kind: domain.CloseRequirementBankAccountExclusion, BankAccountID: "acct-petty",
		Reason: "float under £200", CreatedByPrincipalID: "controller-4"})
	if code, body := pc02Reclose(s, cl, "controller-4"); code != http.StatusForbidden || !strings.Contains(body, "certifier_approved_waiver") {
		t.Fatalf("reclose by the waiver's approver: %d %s, want 403 certifier_approved_waiver", code, body)
	}
	if s.periods["fp-1"].CloseStatus != domain.PeriodAuthorizedReopen {
		t.Fatal("a refused reclose must not move the period")
	}
	if code, body := pc02Reclose(s, cl, "controller-5"); code != http.StatusOK {
		t.Fatalf("an independent reclose: %d %s", code, body)
	}
}

// Recovery: a close refused for a self-waiver is refused before the accounting kernel is touched.
func TestPC02b_ARefusedCloseNeverSealsTheLedger(t *testing.T) {
	s := newStubStore()
	reviewPeriod(s, "fp-k")
	pc02bExclusion(s, "ex-petty", "acct-petty", "controller-1")
	k := &stubKernel{}
	rr := doReq(kernelRouter(s, pc02bClients(), k, false, true, nil), http.MethodPost, "/v1/close/periods/fp-k/hard-close", nil, "controller-1")
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "certifier_approved_waiver") {
		t.Fatalf("%d %s, want 403 certifier_approved_waiver", rr.Code, rr.Body.String())
	}
	if len(k.calls) != 0 {
		t.Fatalf("the kernel was called (%s) for a refused close", k.actions())
	}
	if s.periods["fp-k"].CloseStatus != domain.PeriodCloseReview {
		t.Fatal("the period moved")
	}
}
