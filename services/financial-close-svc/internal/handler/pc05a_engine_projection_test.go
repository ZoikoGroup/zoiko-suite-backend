package handler_test

// Tracker PC-05a (CTO directive ZS-FIN-CTO-002 D1/D2): ACC-06's AP and AR controls mirror the ZS-CONTROL engine's runs;
// the close relies on them only when the engine confirms them live.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/financial-close-svc/internal/domain"
)

const (
	defAR = "def-fin-ctrl-001"
	defAP = "def-fin-ctrl-002"
)

func pc05aPops(hashA, hashB string) []domain.EnginePopulation {
	return []domain.EnginePopulation{
		{PopulationID: "pop-a", Side: "A", RowCount: 3, Totals: []domain.EngineCurrencyTotal{{Currency: "GBP", Count: 3, Total: "800.00"}}, PopulationHash: hashA, Watermark: "ap:98771"},
		{PopulationID: "pop-b", Side: "B", RowCount: 1, Totals: []domain.EngineCurrencyTotal{{Currency: "GBP", Count: 1, Total: "800.00"}}, PopulationHash: hashB, Watermark: "gl:55102"},
	}
}

// pc05aEngine: a certified, passing AP run and AR run for le-1, 2026-10.
func pc05aEngine() engineStub {
	run := func(id, def string) *domain.EngineRun {
		return &domain.EngineRun{RunID: id, LegalEntityID: "le-1", ControlDefinitionID: def, RuleVersion: 3, RuleDigest: "rd-3", PeriodID: "2026-10",
			LifecycleState: domain.EngineLifecycleCertified, ResultState: domain.EngineResultPass, CertificationState: domain.EngineCertCertified, Version: 7}
	}
	return engineStub{
		defs: map[string]string{domain.EngineControlAR: defAR, domain.EngineControlAP: defAP},
		runs: map[string]*domain.EngineRun{"eng-ap-1": run("eng-ap-1", defAP), "eng-ar-1": run("eng-ar-1", defAR)},
		pops: map[string][]domain.EnginePopulation{"eng-ap-1": pc05aPops("ha", "hb"), "eng-ar-1": pc05aPops("hc", "hd")},
	}
}

func pc05aRecord(t *testing.T, s *stubStore, cl *stubClients, body domain.RunSubledgerControlRequest, key string) (int, domain.SubledgerControlRun, string) {
	t.Helper()
	rr := doReqKeyed(newRouter(s, &stubAuthZ{}, cl), http.MethodPost, "/v1/subledger-control/runs", body, "preparer-1", testTenantID, key)
	var run domain.SubledgerControlRun
	_ = json.Unmarshal(rr.Body.Bytes(), &run)
	return rr.Code, run, rr.Body.String()
}

func errCode(body string) string {
	var e struct {
		Code string `json:"error_code"`
	}
	_ = json.Unmarshal([]byte(body), &e)
	return e.Code
}

// An AP control is the engine's current run, mirrored: its id, rule, states, version and both frozen populations by
// reference; MATCHED and POPULATION_ASSERTED for a pass. ACC-06 measures nothing (no subledger or GL call).
func TestPC05a_AnAPControlMirrorsTheEngineRun(t *testing.T) {
	s := newStubStore()
	cl := &stubClients{eng: pc05aEngine()}
	code, run, body := pc05aRecord(t, s, cl, domain.RunSubledgerControlRequest{LegalEntityID: "le-1", FiscalPeriod: "2026-10", Subledger: "AP"}, "k-a1")
	if code != http.StatusCreated {
		t.Fatalf("record: %d %s", code, body)
	}
	e := run.Engine
	if run.Status != "MATCHED" || run.PopulationAssertion != domain.PopulationAsserted || e == nil || e.EngineRunID != "eng-ap-1" ||
		e.ControlCode != domain.EngineControlAP || e.RuleVersion != 3 || e.RuleDigest != "rd-3" || e.RunVersion != 7 ||
		e.LifecycleState != domain.EngineLifecycleCertified || e.CertificationState != domain.EngineCertCertified || len(e.Populations) != 2 ||
		e.Populations[0].PopulationHash != "ha" || e.Populations[1].Watermark != "gl:55102" {
		t.Fatalf("projection %+v engine %+v", run, e)
	}
	if run.SubledgerTotalAmount != 800 || run.GLControlBalanceAmount != 800 || run.DifferenceAmount != 0 || run.CertificationStatus != nil {
		t.Fatalf("figures %+v", run)
	}
	if stored := s.findControlRun(run.ControlRunID); stored == nil || stored.Engine == nil || stored.Engine.EngineRunID != "eng-ap-1" {
		t.Fatalf("stored %+v", stored)
	}
	// A retry with the same key returns the first projection without asking the engine again.
	before := cl.eng.calls
	code, again, _ := pc05aRecord(t, s, cl, domain.RunSubledgerControlRequest{LegalEntityID: "le-1", FiscalPeriod: "2026-10", Subledger: "AP"}, "k-a1")
	if code != http.StatusOK || again.ControlRunID != run.ControlRunID || cl.eng.calls != before {
		t.Fatalf("replay: %d %s, engine asked %d more times", code, again.ControlRunID, cl.eng.calls-before)
	}
}

// What the engine says, ACC-06 shows: a variance is EXCEPTION (asserted), an indeterminate result or a population the
// engine did not freeze is EXCEPTION and not asserted, a superseded run is EXCEPTION.
func TestPC05a_TheEnginesAnswerIsMirrored(t *testing.T) {
	for name, tc := range map[string]struct {
		edit      func(e *engineStub)
		runID     string
		status    string
		assertion string
	}{
		"variance":      {func(e *engineStub) { e.runs["eng-ap-1"].ResultState = domain.EngineResultFail }, "", "EXCEPTION", domain.PopulationAsserted},
		"indeterminate": {func(e *engineStub) { e.runs["eng-ap-1"].ResultState = domain.EngineResultIndeterminate }, "", "EXCEPTION", domain.PopulationNotAsserted},
		"one side only": {func(e *engineStub) { e.pops["eng-ap-1"] = e.pops["eng-ap-1"][:1] }, "", "EXCEPTION", domain.PopulationNotAsserted},
		"no hash":       {func(e *engineStub) { e.pops["eng-ap-1"][1].PopulationHash = "" }, "", "EXCEPTION", domain.PopulationNotAsserted},
		"no watermark":  {func(e *engineStub) { e.pops["eng-ap-1"][0].Watermark = " " }, "", "EXCEPTION", domain.PopulationNotAsserted},
		"superseded": {func(e *engineStub) {
			e.runs["eng-ap-1"].LifecycleState = domain.EngineLifecycleSuperseded
		}, "eng-ap-1", "EXCEPTION", domain.PopulationAsserted},
		"not certified yet, passing": {func(e *engineStub) {
			e.runs["eng-ap-1"].LifecycleState, e.runs["eng-ap-1"].CertificationState = "READY_TO_CERTIFY", "PENDING"
		}, "", "MATCHED", domain.PopulationAsserted},
	} {
		t.Run(name, func(t *testing.T) {
			cl := &stubClients{eng: pc05aEngine()}
			tc.edit(&cl.eng)
			code, run, body := pc05aRecord(t, newStubStore(), cl, domain.RunSubledgerControlRequest{LegalEntityID: "le-1", FiscalPeriod: "2026-10",
				Subledger: "AP", EngineRunID: tc.runID}, "k-"+name)
			if code != http.StatusCreated || run.Status != tc.status || run.PopulationAssertion != tc.assertion {
				t.Fatalf("%d status %q assertion %q, want %q %q: %s", code, run.Status, run.PopulationAssertion, tc.status, tc.assertion, body)
			}
			if run.Status == "EXCEPTION" && len(run.EngineReasons) == 0 {
				t.Fatalf("an exception without reasons: %s", body)
			}
		})
	}
}

// Nothing is recorded when there is nothing to mirror, the engine cannot be asked, or the named run is another
// control's, entity's or period's.
func TestPC05a_NoProjectionWithoutTheRightEngineRun(t *testing.T) {
	for name, tc := range map[string]struct {
		edit  func(e *engineStub)
		req   domain.RunSubledgerControlRequest
		code  int
		error string
	}{
		"no run":          {func(e *engineStub) { delete(e.runs, "eng-ap-1") }, domain.RunSubledgerControlRequest{Subledger: "AP"}, http.StatusConflict, "engine_run_not_found"},
		"not defined":     {func(e *engineStub) { delete(e.defs, domain.EngineControlAP) }, domain.RunSubledgerControlRequest{Subledger: "AP"}, http.StatusConflict, "engine_run_not_found"},
		"engine down":     {func(e *engineStub) { e.err = domain.ErrFinancialControlUnavailable }, domain.RunSubledgerControlRequest{Subledger: "AP"}, http.StatusServiceUnavailable, "financial_control_unavailable"},
		"another control": {func(e *engineStub) {}, domain.RunSubledgerControlRequest{Subledger: "AP", EngineRunID: "eng-ar-1"}, http.StatusConflict, "engine_run_mismatch"},
		"another entity":  {func(e *engineStub) { e.runs["eng-ap-1"].LegalEntityID = "le-2" }, domain.RunSubledgerControlRequest{Subledger: "AP", EngineRunID: "eng-ap-1"}, http.StatusConflict, "engine_run_mismatch"},
		"another period":  {func(e *engineStub) { e.runs["eng-ap-1"].PeriodID = "2026-09" }, domain.RunSubledgerControlRequest{Subledger: "AP", EngineRunID: "eng-ap-1"}, http.StatusConflict, "engine_run_mismatch"},
		"unknown run id":  {func(e *engineStub) {}, domain.RunSubledgerControlRequest{Subledger: "AP", EngineRunID: "nope"}, http.StatusConflict, "engine_run_not_found"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			cl := &stubClients{eng: pc05aEngine()}
			tc.edit(&cl.eng)
			tc.req.LegalEntityID, tc.req.FiscalPeriod = "le-1", "2026-10"
			code, _, body := pc05aRecord(t, s, cl, tc.req, "k-"+name)
			if code != tc.code || errCode(body) != tc.error || len(s.controlRuns) != 0 {
				t.Fatalf("%d %s (runs %d), want %d %s", code, body, len(s.controlRuns), tc.code, tc.error)
			}
		})
	}
}

func TestPC05a_TheSourceIsChecked(t *testing.T) {
	for name, req := range map[string]domain.RunSubledgerControlRequest{
		"engine for assets":       {Subledger: "ASSETS", BookID: "GAAP", ControlAccountMappingKey: "K", Source: domain.ControlSourceEngine},
		"engine run for assets":   {Subledger: "ASSETS", BookID: "GAAP", ControlAccountMappingKey: "K", EngineRunID: "eng-ap-1"},
		"diagnostic with run id":  {Subledger: "AP", ControlAccountMappingKey: "K", Source: domain.ControlSourceTotalsDiagnostic, EngineRunID: "eng-ap-1"},
		"unknown source":          {Subledger: "AP", Source: "MANUAL"},
		"engine for stock counts": {Subledger: "STOCK_COUNT", Source: domain.ControlSourceEngine},
	} {
		t.Run(name, func(t *testing.T) {
			req.LegalEntityID, req.FiscalPeriod = "le-1", "2026-10"
			cl := &stubClients{eng: pc05aEngine()}
			code, _, body := pc05aRecord(t, newStubStore(), cl, req, "k-"+name)
			if code != http.StatusBadRequest || errCode(body) != "invalid_source" || cl.eng.calls != 0 {
				t.Fatalf("%d %s (engine asked %d)", code, body, cl.eng.calls)
			}
		})
	}
}

// The engine owns the lifecycle: a mirrored run is not certified, rejected or reperformed in ACC-06.
func TestPC05a_TheEngineOwnsTheLifecycle(t *testing.T) {
	s := newStubStore()
	cl := &stubClients{eng: pc05aEngine()}
	cl.eng.runs["eng-ap-1"].ResultState = domain.EngineResultFail
	_, run, _ := pc05aRecord(t, s, cl, domain.RunSubledgerControlRequest{LegalEntityID: "le-1", FiscalPeriod: "2026-10", Subledger: "AP"}, "k-l1")
	r := newRouter(s, &stubAuthZ{}, cl)
	for _, c := range []struct{ path, key string }{
		{"/v1/subledger-control/runs/" + run.ControlRunID + "/certify", "k-c"},
		{"/v1/subledger-control/runs/" + run.ControlRunID + "/reject", "k-r"},
		{"/v1/subledger-control/runs/" + run.ControlRunID + "/reperform", "k-p"},
	} {
		rr := doReqKeyed(r, http.MethodPost, c.path, map[string]string{"note": "n", "reason": "r"}, "certifier-9", testTenantID, c.key)
		if rr.Code != http.StatusConflict || errCode(rr.Body.String()) != "engine_owns_control_lifecycle" {
			t.Fatalf("%s: %d %s", c.path, rr.Code, rr.Body.String())
		}
	}
	// ACC-06 opened no exception of its own: the engine's exception is handled there.
	if _, err := s.GetControlExceptionByRun(nil, run.ControlRunID); !errors.Is(err, domain.ErrControlExceptionNotFound) {
		t.Fatalf("ACC-06 opened an exception for an engine run: %v", err)
	}
}

// pc05aProjected is a recorded projection of the AP or AR engine run.
func pc05aProjected(ledger, engineRunID string, at time.Time, cl *stubClients) domain.SubledgerControlRun {
	run := controlRun(ledger, "MATCHED", at, 800, 800)
	er := cl.eng.runs[engineRunID]
	code := map[string]string{"AP": domain.EngineControlAP, "AR": domain.EngineControlAR}[ledger]
	p, err := domain.ProjectEngineRun(*er, cl.eng.pops[engineRunID], code, "le-1", "2026-10")
	if err != nil {
		panic(err)
	}
	run.Engine = &p.Projection
	return run
}

// Hard close relies on an engine control only when the engine confirms it now: certified, passing, unchanged, with the
// same frozen populations. Anything else, or no answer, blocks it.
func TestPC05a_HardCloseConfirmsTheEngineLive(t *testing.T) {
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		edit func(e *engineStub)
		want string // "" means the close goes through
	}{
		"confirmed":           {func(e *engineStub) {}, ""},
		"certification gone":  {func(e *engineStub) { e.runs["eng-ap-1"].CertificationState = "REVOKED" }, "is not certified"},
		"changed since":       {func(e *engineStub) { e.runs["eng-ap-1"].Version = 8 }, "changed since it was recorded"},
		"superseded":          {func(e *engineStub) { s := "eng-ap-2"; e.runs["eng-ap-1"].SupersededByRunID = &s }, "superseded"},
		"population replaced": {func(e *engineStub) { e.pops["eng-ap-1"][0].PopulationHash = "other" }, "differs from the one recorded"},
		"rule changed":        {func(e *engineStub) { e.runs["eng-ap-1"].RuleDigest = "rd-4" }, "rule version differs"},
		"now failing":         {func(e *engineStub) { e.runs["eng-ap-1"].ResultState = domain.EngineResultFail }, "did not pass"},
		"engine down":         {func(e *engineStub) { e.err = domain.ErrFinancialControlUnavailable }, "subledger_control_engine_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			s := octoberStore()
			cl := &stubClients{eng: pc05aEngine()}
			s.controlRuns = append(s.controlRuns, pc05aProjected("AP", "eng-ap-1", at, cl), pc05aProjected("AR", "eng-ar-1", at, cl))
			tc.edit(&cl.eng)
			code, resp, body := lock(t, s, cl)
			if tc.want == "" {
				if code != http.StatusOK {
					t.Fatalf("confirmed engine controls: %d %s", code, body)
				}
				// The signed reliance records what the engine confirmed: run, version and populations.
				var rel domain.CloseReliance
				if err := json.Unmarshal([]byte(s.evidence[0].RelianceManifest), &rel); err != nil {
					t.Fatal(err)
				}
				seen := 0
				for _, c := range rel.SubledgerControls {
					if c.Engine == nil || c.Engine.RunVersion != 7 || len(c.Engine.Populations) != 2 || c.Engine.Populations[0].PopulationHash == "" {
						t.Fatalf("reliance without the engine's evidence: %+v", c)
					}
					seen++
				}
				if seen != 2 {
					t.Fatalf("reliance has %d engine controls, want 2", seen)
				}
				return
			}
			requireBlockedWith(t, code, resp, body, tc.want)
			if name != "engine down" {
				requireBlockedWith(t, code, resp, body, "subledger_control_engine_not_reliable: the AP control")
			}
		})
	}
}

// An engine exception blocks with its own words, not a totals comparison.
func TestPC05a_AnEngineExceptionBlocksTheClose(t *testing.T) {
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	s := octoberStore()
	cl := &stubClients{eng: pc05aEngine()}
	cl.eng.runs["eng-ap-1"].ResultState = domain.EngineResultFail
	ap := pc05aProjected("AP", "eng-ap-1", at, cl)
	ap.Status = "EXCEPTION"
	s.controlRuns = append(s.controlRuns, ap, pc05aProjected("AR", "eng-ar-1", at, cl))
	code, resp, body := lock(t, s, cl)
	requireBlockedWith(t, code, resp, body, "subledger_control_engine_exception: the AP control", "result FAIL")
	if strings.Contains(body, "does not agree with GL control account") {
		t.Fatalf("an engine exception was described as a totals comparison: %s", body)
	}
}

// The blocking-controls view names an engine control the engine no longer confirms.
func TestPC05a_TheBlockingViewShowsAnUnconfirmedEngineControl(t *testing.T) {
	at := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	s := octoberStore()
	cl := &stubClients{eng: pc05aEngine()}
	s.controlRuns = append(s.controlRuns, pc05aProjected("AP", "eng-ap-1", at, cl), pc05aProjected("AR", "eng-ar-1", at, cl))
	cl.eng.runs["eng-ap-1"].Version = 9
	rr := doReq(newRouter(s, &stubAuthZ{}, cl), http.MethodGet, "/v1/subledger-control/blocking?legal_entity_id=le-1&fiscal_period=2026-10", nil, "viewer-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("blocking: %d %s", rr.Code, rr.Body.String())
	}
	var items []domain.CloseBlockingControl
	_ = json.Unmarshal(rr.Body.Bytes(), &items)
	found := false
	for _, it := range items {
		if it.Subledger == "AP" && it.BlockingReason == domain.CloseBlockingReasonEngineNotReliable && strings.Contains(it.Issue, "changed since it was recorded") {
			found = true
		}
		if it.Subledger == "AR" {
			t.Fatalf("the confirmed AR control is listed as blocking: %+v", it)
		}
	}
	if !found {
		t.Fatalf("AP not listed as ENGINE_NOT_RELIABLE: %s", rr.Body.String())
	}
}
