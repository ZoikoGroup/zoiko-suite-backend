package handler_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Tracker PC-05 D3 (ZS-FIN-CTO-002 D3, SPEC_DEVIATIONS B42): a control run this service measures compares live totals with
// no asserted cut-off population. It is labelled POPULATION_NOT_ASSERTED, it is a diagnostic, and it can neither be
// certified nor satisfy a required control at hard close. Soft close does not consult the runs and is unaffected.

// notAsserted is controlRun as ACC-06 records it today: matched on live totals, no asserted population.
func notAsserted(run domain.SubledgerControlRun) domain.SubledgerControlRun {
	run.PopulationAssertion = domain.PopulationNotAsserted
	return run
}

// A run recorded over HTTP is labelled POPULATION_NOT_ASSERTED, in the response and in the store.
func TestPC05_ARecordedRunIsLabelledNotAsserted(t *testing.T) {
	s := newStubStore()
	cl := &stubClients{arSubledgerTotal: 1200, trialBalances: map[string]float64{"CTRL-AR": 1200},
		controlAccountCodes: map[string]string{"AR_CONTROL": "CTRL-AR"}}
	r := newRouter(s, &stubAuthZ{}, cl)
	start := domain.RunSubledgerControlRequest{LegalEntityID: "le-1", FiscalPeriod: "2026-10", Subledger: "AR", ControlAccountMappingKey: "AR_CONTROL", Source: domain.ControlSourceTotalsDiagnostic}
	rr := doReqKeyed(r, http.MethodPost, "/v1/subledger-control/runs", start, "preparer-1", testTenantID, "k-pc05-1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("run: %d %s", rr.Code, rr.Body.String())
	}
	var run domain.SubledgerControlRun
	if err := json.Unmarshal(rr.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.Status != "MATCHED" || run.PopulationAssertion != domain.PopulationNotAsserted {
		t.Fatalf("recorded run: status %q population_assertion %q, want MATCHED %q", run.Status, run.PopulationAssertion, domain.PopulationNotAsserted)
	}
	if !strings.Contains(rr.Body.String(), `"population_assertion":"POPULATION_NOT_ASSERTED"`) {
		t.Fatalf("the response does not carry the label: %s", rr.Body.String())
	}
	if stored := s.findControlRun(run.ControlRunID); stored == nil || stored.PopulationAssertion != domain.PopulationNotAsserted {
		t.Fatalf("stored run: %+v", stored)
	}
}

// Hard close: a totals-only MATCHED run does not satisfy the required control, and the blocker says why. Only the
// not-asserted control is named; the asserted one is satisfied.
func TestPC05_ATotalsOnlyRunDoesNotSatisfyTheHardClose(t *testing.T) {
	s := octoberStore()
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	ar := notAsserted(controlRun("AR", "MATCHED", at, 1200, 1200))
	s.controlRuns = append(s.controlRuns, ar, controlRun("AP", "MATCHED", at, 800, 800))
	code, resp, body := lock(t, s, &stubClients{})
	requireBlockedWith(t, code, resp, body,
		"subledger_control_population_not_asserted: the latest AR control run ("+ar.ControlRunID+")", "POPULATION_NOT_ASSERTED")
	for _, issue := range resp.BlockingIssues {
		if strings.Contains(issue, "AP") && strings.Contains(issue, "population_not_asserted") {
			t.Fatalf("the asserted AP run was named: %s", issue)
		}
	}
	if s.periods["fp-oct"].CloseStatus == domain.PeriodHardClosed {
		t.Fatal("the period was hard closed on a diagnostic")
	}

	// The same books with both runs asserted close.
	s2 := octoberStore()
	bothMatched(s2)
	if code, _, body := lock(t, s2, &stubClients{}); code != http.StatusOK {
		t.Fatalf("asserted runs must satisfy the close: %d %s", code, body)
	}
}

// An EXCEPTION run still reports its break, not the population label: the break is the more important finding.
func TestPC05_ABreakIsStillReportedAsABreak(t *testing.T) {
	s := octoberStore()
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	s.controlRuns = append(s.controlRuns,
		notAsserted(controlRun("AR", "EXCEPTION", at, 6200, 1200)), controlRun("AP", "MATCHED", at, 800, 800))
	code, resp, body := lock(t, s, &stubClients{})
	requireBlockedWith(t, code, resp, body, "subledger_control_exception: AR subledger total 6200.00")
	if strings.Contains(body, "population_not_asserted") {
		t.Fatalf("an EXCEPTION run was reported as a population finding: %s", body)
	}
}

// Soft close does not consult the control runs (ZS-FIN-CTO-002 D3: "soft close is unaffected").
func TestPC05_SoftCloseIsUnaffected(t *testing.T) {
	s := newStubStore()
	newOpenPeriod(s, "fp-1")
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	s.controlRuns = append(s.controlRuns,
		notAsserted(controlRun("AR", "MATCHED", at, 1200, 1200)), notAsserted(controlRun("AP", "MATCHED", at, 800, 800)))
	rr := doReq(newGatedRouter(s, &stubAuthZ{}, closeClients()), http.MethodPost, "/v1/close/periods/fp-1/soft-close", nil, "accountant-1")
	if rr.Code != http.StatusOK || s.periods["fp-1"].CloseStatus != domain.PeriodSoftClose {
		t.Fatalf("soft-close with totals-only runs: %d %s", rr.Code, rr.Body.String())
	}
}

// GetCloseBlockingControls agrees with the close: the totals-only run is listed with POPULATION_NOT_ASSERTED; an asserted
// run is not listed.
func TestPC05_TheBlockingReadNamesTheReason(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	ar := stubControlRun(t, s, "le-1", "AR", "", "MATCHED", "preparer", at)
	ap := stubControlRun(t, s, "le-1", "AP", "", "MATCHED", "preparer", at)
	assertStubPopulation(t, s, ap.ControlRunID)

	rr := doReq(r, http.MethodGet, "/v1/subledger-control/blocking?legal_entity_id=le-1", nil, "viewer")
	if rr.Code != http.StatusOK {
		t.Fatalf("blocking controls: %d %s", rr.Code, rr.Body.String())
	}
	var controls []domain.CloseBlockingControl
	if err := json.Unmarshal(rr.Body.Bytes(), &controls); err != nil {
		t.Fatal(err)
	}
	if len(controls) != 1 {
		t.Fatalf("blocking controls %+v, want only AR", controls)
	}
	got := controls[0]
	if got.Subledger != "AR" || got.BlockingReason != domain.CloseBlockingReasonPopulationNotAsserted ||
		got.LatestRun == nil || got.LatestRun.ControlRunID != ar.ControlRunID ||
		!strings.Contains(got.Issue, "subledger_control_population_not_asserted") {
		t.Fatalf("AR: %+v", got)
	}
}

// Certification of a totals-only run is refused with 409 population_not_asserted and records nothing; the maker-checker
// refusal still comes first; rejecting it (FAILED) stays possible.
func TestPC05_ATotalsOnlyRunCannotBeCertified(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	run := stubControlRun(t, s, "le-1", "AR", "", "MATCHED", "preparer", time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC))
	path := "/v1/subledger-control/runs/" + run.ControlRunID

	if rr := doReq(r, http.MethodPost, path+"/certify", map[string]string{}, "preparer"); rr.Code != http.StatusForbidden ||
		governanceErrorCode(t, rr.Body.Bytes()) != "control_self_certification" {
		t.Fatalf("the preparer certifies: %d %s, want 403 control_self_certification", rr.Code, rr.Body.String())
	}
	rr := doReq(r, http.MethodPost, path+"/certify", map[string]string{"note": "looks right"}, "certifier")
	if rr.Code != http.StatusConflict || governanceErrorCode(t, rr.Body.Bytes()) != "population_not_asserted" {
		t.Fatalf("certify: %d %s, want 409 population_not_asserted", rr.Code, rr.Body.String())
	}
	if stored := s.findControlRun(run.ControlRunID); stored.CertificationStatus != nil {
		t.Fatalf("a refused certification recorded a decision: %+v", stored)
	}
	rr = doReq(r, http.MethodPost, path+"/reject", map[string]string{"reason": "totals only; no population"}, "certifier")
	if rr.Code != http.StatusOK {
		t.Fatalf("reject: %d %s", rr.Code, rr.Body.String())
	}
	if stored := s.findControlRun(run.ControlRunID); stored.CertificationStatus == nil || *stored.CertificationStatus != domain.ControlCertificationFailed {
		t.Fatalf("rejected run: %+v", stored)
	}
}
