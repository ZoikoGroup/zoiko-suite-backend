package handler_test

// Tracker PC-03e (ACC-10): the revaluation facts the store writes when a run is started, reversed or approved carry the
// caller's X-Correlation-ID, trimmed.

import (
	"fmt"
	"net/http"
	"testing"

	"zoiko.io/financial-close-svc/internal/domain"
)

func TestPC03e_RevaluationWritesCarryTheCallersCorrelation(t *testing.T) {
	s := newStubStore()
	cl := &stubClients{
		trialBalances: map[string]float64{"1100-ForeignCash": 4400.00},
		accountTypes:  map[string]string{"1100-ForeignCash": domain.AccountTypeAsset},
	}
	r := newRouter(s, &stubAuthZ{}, cl)
	rr := pc03bReq(r, "/v1/fx-revaluations/", domain.StartRevaluationRequest{
		CurrencyCode: testCurrency, LegalEntityID: "le-1", FiscalPeriod: "2026-01", FXGainLossAccountCode: "7100-FXGainLoss",
		RateSet: map[string]float64{"EUR": 1.15},
		Items:   []domain.RevaluationItemInput{{AccountCode: "1100-ForeignCash", CurrencyCode: "EUR", ForeignAmount: 4000}},
	}, "preparer-1", "pc03e-start", "", " corr-start ")
	if rr.Code != http.StatusCreated {
		t.Fatalf("start: %d %s", rr.Code, rr.Body.String())
	}

	s.fxRuns["run-1"] = &domain.FXRevaluationRun{CurrencyCode: testCurrency, RunID: "run-1", LegalEntityID: "le-1",
		Status: domain.FXRevaluationStatusReview, CreatedByPrincipalID: "preparer-1"}
	if rr := pc03bReq(r, "/v1/fx-revaluations/run-1/approve", struct{}{}, "approver-1", "pc03e-approve", "", "corr-approve"); rr.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
	}

	s.fxRuns["run-2"] = &domain.FXRevaluationRun{CurrencyCode: testCurrency, RunID: "run-2", LegalEntityID: "le-1",
		Status: domain.FXRevaluationStatusPosted, CreatedByPrincipalID: "preparer-1"}
	if rr := pc03bReq(r, "/v1/fx-revaluations/reverse", domain.ReversePriorRevaluationRequest{PriorRunID: "run-2"}, "preparer-2", "", "", "corr-reverse"); rr.Code != http.StatusCreated {
		t.Fatalf("reverse: %d %s", rr.Code, rr.Body.String())
	}

	if fmt.Sprint(s.correlations) != "[corr-start corr-approve corr-reverse]" {
		t.Fatalf("correlations %q", s.correlations)
	}
}
