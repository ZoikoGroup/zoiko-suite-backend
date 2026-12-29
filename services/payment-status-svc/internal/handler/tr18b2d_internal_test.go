package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/payment-status-svc/internal/domain"
)

func decode18b2d(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %v: %s", err, w.Body.String())
	}
	return body
}

// writeError's split (TR-18b2d, B16): a code stays the code with no detail; a
// sentence is the detail under the status's code.
func TestTR18b2d_WriteErrorSplitsCodeFromSentence(t *testing.T) {
	w := httptest.NewRecorder()
	writeError(w, http.StatusServiceUnavailable, "store_unavailable")
	body := decode18b2d(t, w)
	if _, has := body["detail"]; has || body["code"] != "store_unavailable" || body["error"] != "store_unavailable" || body["retryable"] != true {
		t.Errorf("a code is not a detail: %v", body)
	}
	w = httptest.NewRecorder()
	writeError(w, http.StatusBadRequest, "legal_entity_id is required")
	body = decode18b2d(t, w)
	if body["detail"] != "legal_entity_id is required" || body["code"] != "invalid_request" || w.Code != http.StatusBadRequest {
		t.Errorf("a sentence is the detail: %v", body)
	}
}

// Every governed final state is a final-state conflict; every other status is
// an invalid transition, with the caller's detail unchanged.
func TestTR18b2d_WritePaymentStateConflictCoversEveryStatus(t *testing.T) {
	for _, s := range []domain.ExecutionStatus{
		domain.StatusPrepared, domain.StatusSubmitted, domain.StatusPendingUnknown, domain.StatusAccepted, domain.StatusPending,
		domain.StatusSettled, domain.StatusRejected, domain.StatusCancelled, domain.StatusReturned,
	} {
		w := httptest.NewRecorder()
		writePaymentStateConflict(w, s, "refused")
		body := decode18b2d(t, w)
		wantCode, wantDetail := "invalid_transition", "refused"
		if domain.IsFinal(s) {
			wantCode, wantDetail = "final_state_conflict", "refused (the payment is "+string(s)+", a governed final state)"
		}
		if w.Code != http.StatusConflict || body["code"] != wantCode || body["detail"] != wantDetail {
			t.Errorf("%s: %d %v", s, w.Code, body)
		}
	}
}
