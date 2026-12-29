package handler_test

// Tracker PC-03a: the accrual events the store writes name the request that caused them. The handler hands the
// caller's X-Correlation-ID to the store; when there is none, recognition and reversal use the business key they
// already send to the general ledger.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPC03a_AccrualWritesCarryTheCorrelationID(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	id := createApprovedAccrual(t, s, r, 900.00, 3, "2026-01")

	s.correlations = nil
	recognizeOnePeriod(t, r, id, "2026-01") // no X-Correlation-ID
	if len(s.correlations) != 1 || s.correlations[0] != id+":2026-01" {
		t.Fatalf("recognition without a caller id: %q, want the business key %q", s.correlations, id+":2026-01")
	}

	s.correlations = nil
	body, _ := json.Marshal(map[string]string{"reason": "estimate corrected"})
	req := httptest.NewRequest(http.MethodPost, "/v1/accruals/"+id+"/recognitions/2026-01/reverse", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", "reverser-1")
	req.Header.Set("X-Tenant-Id", testTenantID)
	req.Header.Set("Idempotency-Key", "pc03a-reverse")
	req.Header.Set("X-Correlation-ID", "  corr-from-caller ")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated && rr.Code != http.StatusOK {
		t.Fatalf("reverse: %d %s", rr.Code, rr.Body.String())
	}
	if len(s.correlations) != 1 || s.correlations[0] != "corr-from-caller" {
		t.Fatalf("reversal with a caller id: %q, want the caller's (trimmed)", s.correlations)
	}
}
