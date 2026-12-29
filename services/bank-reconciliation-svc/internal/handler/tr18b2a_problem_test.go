package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/contract/banking"
	"zoiko.io/identity-envelope/apicontract"
)

type tr18b2aProblem struct {
	Type, Title, Detail, Instance, Code, Error, RequestID, CorrelationID string
	Status                                                               int
	Retryable                                                            bool
}

func (p *tr18b2aProblem) UnmarshalJSON(b []byte) error {
	var m struct {
		Type          string `json:"type"`
		Title         string `json:"title"`
		Status        int    `json:"status"`
		Detail        string `json:"detail"`
		Instance      string `json:"instance"`
		Code          string `json:"code"`
		Error         string `json:"error"`
		RequestID     string `json:"request_id"`
		CorrelationID string `json:"correlation_id"`
		Retryable     bool   `json:"retryable"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	*p = tr18b2aProblem{m.Type, m.Title, m.Detail, m.Instance, m.Code, m.Error, m.RequestID, m.CorrelationID, m.Status, m.Retryable}
	return nil
}

// tr18b2aServe sends a request through the routes as cmd/server wires them:
// apicontract.RequestID outside, apicontract.CaptureRequest innermost.
func tr18b2aServe(t *testing.T, routes http.Handler, method, path, principal string) (*httptest.ResponseRecorder, tr18b2aProblem) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", testTenant)
	req.Header.Set("X-Request-Id", "req-tr18b2a")
	req.Header.Set("X-Correlation-ID", "corr-tr18b2a")
	req.Header.Set("If-Match", `"1"`)
	req.Header.Set("Idempotency-Key", "tr18b2a-key")
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	rr := httptest.NewRecorder()
	apicontract.RequestID(apicontract.CaptureRequest(routes)).ServeHTTP(rr, req)
	var p tr18b2aProblem
	if err := json.Unmarshal(rr.Body.Bytes(), &p); err != nil {
		t.Fatalf("not JSON: %s", rr.Body.String())
	}
	if rr.Header().Get("Content-Type") != "application/problem+json" || p.Status != rr.Code || p.Code == "" ||
		p.Error != p.Code || p.RequestID != "req-tr18b2a" || p.CorrelationID != "corr-tr18b2a" ||
		p.Instance != "urn:zoikosuite:problem:req-tr18b2a" {
		t.Fatalf("not a complete §12 problem: %d %v %s", rr.Code, rr.Header(), rr.Body.String())
	}
	return rr, p
}

// TR-18b2a (B68): a certification refused while something is unresolved is
// RECONCILIATION_UNRESOLVED; the code and status are unchanged.
func TestTR18b2a_AnUnresolvedCertificationIsABankingProblem(t *testing.T) {
	for _, c := range []struct {
		err  error
		code string
	}{
		{domain.ErrReconcilingItemsPending, "reconciling_items_pending"},
		{domain.ErrMaterialResidualBlocked, "material_residual_blocked"},
		{domain.ErrBalanceUnexplainedDifference, "balance_unexplained_difference"},
	} {
		s := newStubStore()
		s.certifyRunErr = c.err
		rr, p := tr18b2aServe(t, newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{}), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", "certifier-1")
		if rr.Code != http.StatusUnprocessableEntity || p.Code != c.code || p.Detail == "" || p.Retryable ||
			p.Type != banking.ProblemReconciliationUnresolved.URI() || p.Title != banking.ProblemReconciliationUnresolved.Title() {
			t.Errorf("%s: %d %+v", c.code, rr.Code, p)
		}
	}
}

// Any other refusal keeps its code's own type.
func TestTR18b2a_OtherRefusalsKeepTheirOwnType(t *testing.T) {
	s := newStubStore()
	s.certifyRunErr = domain.ErrBalanceNotProven
	rr, p := tr18b2aServe(t, newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{}), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", "certifier-1")
	if rr.Code != http.StatusUnprocessableEntity || p.Code != "balance_not_proven" ||
		p.Type != "https://api.zoikosuite.com/problems/balance-not-proven" || p.Title != "Unprocessable Entity" {
		t.Fatalf("%d %+v", rr.Code, p)
	}
	rr, p = tr18b2aServe(t, newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubLedger{}), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", "")
	if rr.Code != http.StatusUnauthorized || p.Code != "identity_missing" {
		t.Fatalf("%d %+v", rr.Code, p)
	}
}
