package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Tracker PC-04 (SPEC_DEVIATIONS A1, B40): over HTTP, a broken control is refused a fresh run before anything is measured,
// is reperformed at POST /v1/subledger-control/runs/{id}/reperform once its break is resolved, and the reperformance measures
// the control account the broken run measured.
func TestPC04Handler_ABreakIsReperformedNotRunAgain(t *testing.T) {
	s := newStubStore()
	broke := stubControlRun(t, s, "le-1", "AR", "", "EXCEPTION", "preparer-1", time.Now().UTC().Add(-time.Hour))
	cl := &stubClients{
		arSubledgerTotal: 1200,
		trialBalances:    map[string]float64{"CTRL-AR": 1200},
		trialBalErr:      errors.New("the ledger must not be asked: the run is refused first"),
		mappingErr:       errors.New("a reperformance must not resolve the mapping again"),
	}
	var checked []string
	authz := &recordingAuthZ{onCheck: func(principalID, legalEntityID, action string) error {
		checked = append(checked, principalID+"|"+legalEntityID+"|"+action)
		return nil
	}}
	r := newRouterWithAuthZ(s, authz, cl)
	start := domain.RunSubledgerControlRequest{LegalEntityID: "le-1", FiscalPeriod: "2026-10", Subledger: "AR", ControlAccountMappingKey: "AR_CONTROL", Source: domain.ControlSourceTotalsDiagnostic}
	runs := "/v1/subledger-control/runs/"
	reperform := runs + broke.ControlRunID + "/reperform"
	expect := func(what string, status int, errCode string, rr *http.Response, body []byte) {
		t.Helper()
		if rr.StatusCode != status {
			t.Fatalf("%s: %d %s, want %d", what, rr.StatusCode, body, status)
		}
		if errCode != "" {
			if got := governanceErrorCode(t, body); got != errCode {
				t.Fatalf("%s: error_code %q, want %q", what, got, errCode)
			}
		}
	}
	do := func(path string, body any, principal, key string) (*http.Response, []byte) {
		rr := doReqKeyed(r, http.MethodPost, path, body, principal, testTenantID, key)
		return rr.Result(), rr.Body.Bytes()
	}

	res, body := do(runs, start, "preparer-1", "k-start-1")
	expect("start over an unresolved break", http.StatusUnprocessableEntity, "control_has_unresolved_exception", res, body)
	res, body = do(reperform, nil, "preparer-1", "k-rep-0")
	expect("reperform before resolution", http.StatusUnprocessableEntity, "control_has_unresolved_exception", res, body)

	exc := stubExceptionFor(t, s, broke)
	if _, err := s.RecordResolution(context.Background(), exc.ControlExceptionID, "credit note CN-7 posted late", "resolver-1", "c"); err != nil {
		t.Fatal(err)
	}
	res, body = do(runs, start, "preparer-1", "k-start-2")
	expect("start over a resolved break", http.StatusConflict, "control_requires_reperformance", res, body)
	if len(s.controlRuns) != 1 {
		t.Fatalf("refused requests recorded runs: %d", len(s.controlRuns))
	}

	res, body = do(reperform, nil, "preparer-1", "")
	expect("reperform without a key", http.StatusBadRequest, "idempotency_key_required", res, body)

	cl.trialBalErr = nil
	checked = nil
	res, body = do(reperform, nil, "preparer-2", "k-rep-1")
	expect("reperform", http.StatusCreated, "", res, body)
	var again domain.SubledgerControlRun
	if err := json.Unmarshal(body, &again); err != nil {
		t.Fatal(err)
	}
	if again.ReperformanceOfRunID != broke.ControlRunID || again.Status != "MATCHED" || again.ControlAccountCode != "CTRL-AR" ||
		again.RunByPrincipalID != "preparer-2" || again.FiscalPeriod != "2026-10" {
		t.Fatalf("reperformance %+v", again)
	}
	if len(checked) != 1 || checked[0] != "preparer-2|le-1|SUBLEDGER_CONTROL_RUN" {
		t.Fatalf("authorization asked %v, want the run permission on the prior run's entity", checked)
	}

	cl.trialBalErr = errors.New("general-ledger-svc unreachable")
	res, body = do(reperform, nil, "preparer-2", "k-rep-1")
	expect("retry", http.StatusOK, "", res, body)
	var replay domain.SubledgerControlRun
	_ = json.Unmarshal(body, &replay)
	if replay.ControlRunID != again.ControlRunID || len(s.controlRuns) != 2 {
		t.Fatalf("retry answered %s (%d runs), want %s", replay.ControlRunID, len(s.controlRuns), again.ControlRunID)
	}
	res, body = do(runs+again.ControlRunID+"/reperform", nil, "preparer-2", "k-rep-1")
	expect("same key, another run", http.StatusConflict, "idempotency_key_conflict", res, body)
	res, body = do(runs, start, "preparer-2", "k-rep-1")
	expect("a reperform key reused to start", http.StatusConflict, "idempotency_key_conflict", res, body)

	res, body = do(reperform, nil, "preparer-2", "k-rep-2")
	expect("reperform twice", http.StatusConflict, "control_already_reperformed", res, body)
	res, body = do(runs+broke.ControlRunID+"/certify", domain.CertifyControlRequest{}, "certifier-1", "")
	expect("certify the replaced run", http.StatusConflict, "control_already_reperformed", res, body)
	res, body = do(runs+again.ControlRunID+"/certify", domain.CertifyControlRequest{}, "resolver-1", "")
	expect("the break's resolver certifies the reperformance", http.StatusForbidden, "control_self_certification", res, body)
	res, body = do(runs+again.ControlRunID+"/certify", domain.CertifyControlRequest{}, "certifier-1", "")
	expect("certify a totals-only reperformance (PC-05 D3)", http.StatusConflict, "population_not_asserted", res, body)

	res, body = do(runs+"run-unknown/reperform", nil, "preparer-2", "k-rep-3")
	expect("reperform an unknown run", http.StatusNotFound, "control_run_not_found", res, body)

	cl.trialBalErr, cl.mappingErr = nil, nil
	cl.controlAccountCodes = map[string]string{"AR_CONTROL": "CTRL-AR"}
	res, body = do(runs, start, "preparer-1", "k-start-3")
	expect("start after the control passed", http.StatusCreated, "", res, body)
}

// Only the control's latest run is reperformed; a denied caller reperforms nothing.
func TestPC04Handler_WhatCannotBeReperformed(t *testing.T) {
	s := newStubStore()
	at := time.Now().UTC().Add(-time.Hour)
	older := stubControlRun(t, s, "le-1", "AR", "", "MATCHED", "preparer-1", at)
	stubControlRun(t, s, "le-1", "AR", "", "MATCHED", "preparer-1", at.Add(time.Minute))
	cl := &stubClients{arSubledgerTotal: 1200, trialBalances: map[string]float64{"CTRL-AR": 1200}}
	r := newRouter(s, &stubAuthZ{}, cl)
	rr := doReqKeyed(r, http.MethodPost, "/v1/subledger-control/runs/"+older.ControlRunID+"/reperform", nil, "preparer-2", testTenantID, "k1")
	if rr.Code != http.StatusConflict || governanceErrorCode(t, rr.Body.Bytes()) != "control_run_not_latest" {
		t.Fatalf("reperform a run that is not the latest: %d %s", rr.Code, rr.Body.String())
	}

	denied := newRouter(s, &stubAuthZ{err: domain.ErrAuthorizationDenied}, cl)
	rr = doReqKeyed(denied, http.MethodPost, "/v1/subledger-control/runs/"+older.ControlRunID+"/reperform", nil, "preparer-2", testTenantID, "k2")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("denied caller: %d %s", rr.Code, rr.Body.String())
	}
	if len(s.controlRuns) != 2 {
		t.Fatalf("refused reperformances recorded runs: %d", len(s.controlRuns))
	}
}
