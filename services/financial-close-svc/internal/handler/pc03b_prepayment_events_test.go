package handler_test

// Tracker PC-03b: the prepayment events the store writes name the request that caused them and the person who acted.
// The handler hands the caller's X-Correlation-ID to the store (else the business key it already sends to the general
// ledger), keeps If-Match alongside it, and passes the acting principal to Modify and Complete, whose rows do not
// record one.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/financial-close-svc/internal/domain"
)

func pc03bReq(r chi.Router, path string, body any, principalID, key, ifMatch, correlationID string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(body)
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Tenant-Id", testTenantID)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	if correlationID != "" {
		req.Header.Set("X-Correlation-ID", correlationID)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func TestPC03b_PrepaymentWritesCarryTheCorrelationAndTheActor(t *testing.T) {
	t.Run("final recognition completes the schedule as its runner, under one id", func(t *testing.T) {
		s := newStubStore()
		r := newRouter(s, &stubAuthZ{}, &stubClients{})
		id := createApprovedPrepayment(t, s, r, 300, 1, "2026-01")
		s.correlations, s.actors = nil, nil
		rr := pc03bReq(r, "/v1/prepayments/"+id+"/recognize", domain.RunPrepaymentRecognitionRequest{FiscalPeriod: "2026-01"}, "runner-1", "", "", "")
		if rr.Code != http.StatusCreated {
			t.Fatalf("recognize: %d %s", rr.Code, rr.Body.String())
		}
		want := id + ":2026-01"
		if fmt.Sprint(s.correlations) != fmt.Sprint([]string{want, want}) {
			t.Fatalf("correlations %q, want the business key on the recognition and the completion", s.correlations)
		}
		if fmt.Sprint(s.actors) != "[complete:runner-1]" {
			t.Fatalf("actors %q, want the runner completing", s.actors)
		}
		if s.prepaymentSchedules[id].Status != domain.PrepaymentStatusCompleted {
			t.Fatalf("status %s", s.prepaymentSchedules[id].Status)
		}
	})

	t.Run("modify keeps If-Match and passes the caller's id and the requester", func(t *testing.T) {
		s := newStubStore()
		r := newRouter(s, &stubAuthZ{}, &stubClients{})
		id := createApprovedPrepayment(t, s, r, 1200, 12, "2026-01")
		s.correlations, s.actors = nil, nil
		ifMatch := fmt.Sprintf(`"%d"`, stubVersionOf(s.prepaymentSchedules[id].Version))
		rr := pc03bReq(r, "/v1/prepayments/"+id+"/modify", domain.ModifyFutureScheduleRequest{TotalAmount: 2400, PeriodCount: 24, Reason: "renewal"},
			"modifier-1", "pc03b-modify", ifMatch, " corr-mod ")
		if rr.Code != http.StatusAccepted {
			t.Fatalf("modify: %d %s", rr.Code, rr.Body.String())
		}
		if fmt.Sprint(s.correlations) != "[corr-mod]" || fmt.Sprint(s.actors) != "[request:modifier-1]" {
			t.Fatalf("correlations %q actors %q", s.correlations, s.actors)
		}
		// Without If-Match the store still refuses: the correlation did not displace the expected version.
		rr = pc03bReq(r, "/v1/prepayments/"+id+"/modify", domain.ModifyFutureScheduleRequest{TotalAmount: 2400, PeriodCount: 24, Reason: "renewal"},
			"modifier-1", "pc03b-modify-2", "", "corr-mod")
		if rr.Code == http.StatusAccepted {
			t.Fatalf("modify without If-Match: %d %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("terminate shares the settlement's id", func(t *testing.T) {
		s := newStubStore()
		r := newRouter(s, &stubAuthZ{}, &stubClients{})
		id := createApprovedPrepayment(t, s, r, 1200, 12, "2026-01")
		s.correlations, s.actors = nil, nil
		ifMatch := fmt.Sprintf(`"%d"`, stubVersionOf(s.prepaymentSchedules[id].Version))
		rr := pc03bReq(r, "/v1/prepayments/"+id+"/terminate", domain.TerminatePrepaymentRequest{
			Reason: "contract ended", FinalBalanceTreatment: domain.TerminationTreatmentRecognizeRemaining, FiscalPeriod: "2026-02",
		}, "terminator-1", "pc03b-terminate", ifMatch, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("terminate: %d %s", rr.Code, rr.Body.String())
		}
		want := id + ":" + domain.TerminationPseudoPeriod
		if fmt.Sprint(s.correlations) != fmt.Sprint([]string{want, want}) {
			t.Fatalf("correlations %q, want the settlement key on the settlement and the termination", s.correlations)
		}
	})

	t.Run("create passes the caller's id", func(t *testing.T) {
		s := newStubStore()
		r := newRouter(s, &stubAuthZ{}, &stubClients{})
		rr := pc03bReq(r, "/v1/prepayments/", domain.CreatePrepaymentRequest{
			CurrencyCode: testCurrency, LegalEntityID: "le-1", Description: "x", TotalAmount: 1200, StartFiscalPeriod: "2026-01",
			PeriodCount: 12, DebitAccountCode: "6200", CreditAccountCode: "1400",
		}, "preparer-1", "pc03b-create", "", "corr-create")
		if rr.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
		}
		if fmt.Sprint(s.correlations) != "[corr-create]" {
			t.Fatalf("correlations %q", s.correlations)
		}
	})
}
