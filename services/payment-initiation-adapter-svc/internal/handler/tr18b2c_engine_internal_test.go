package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/contract/banking"
	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/providers"
)

// TR-18b2c (B19): the provider engine's refusals. A payload that differs from
// the one first sent is PAYMENT_SUBJECT_CHANGED; an attempt already being sent
// is only in flight; the rest keep their own codes.
func TestTR18b2c_EngineRefusals(t *testing.T) {
	h := &Handler{log: zap.NewNop()}
	a := &domain.PaymentInitiationAttempt{AttemptID: "a1"}
	for _, c := range []struct {
		err    error
		status int
		code   string
		typ    string
	}{
		{providers.ErrPayloadChanged, http.StatusConflict, "payload_changed", banking.ProblemPaymentSubjectChanged.URI()},
		{fmt.Errorf("wrapped: %w", providers.ErrPayloadChanged), http.StatusConflict, "payload_changed", banking.ProblemPaymentSubjectChanged.URI()},
		{providers.ErrInFlight, http.StatusConflict, "attempt_in_flight", "https://api.zoikosuite.com/problems/attempt-in-flight"},
		{providers.ErrNotBefore, http.StatusTooManyRequests, "provider_not_before", "https://api.zoikosuite.com/problems/provider-not-before"},
		{providers.ErrCircuitOpen, http.StatusServiceUnavailable, "provider_circuit_open", "https://api.zoikosuite.com/problems/provider-circuit-open"},
		{fmt.Errorf("%w: limit", providers.ErrConnectorRefused), http.StatusUnprocessableEntity, "connector_refused", "https://api.zoikosuite.com/problems/connector-refused"},
		{providers.ErrProfileMismatch, http.StatusUnprocessableEntity, "provider_profile_unusable", "https://api.zoikosuite.com/problems/provider-profile-unusable"},
		{providers.ErrCredentialRefused, http.StatusUnprocessableEntity, "credential_refused", "https://api.zoikosuite.com/problems/credential-refused"},
		{providers.ErrConnectorDown, http.StatusServiceUnavailable, "dependency_unavailable", "https://api.zoikosuite.com/problems/dependency-unavailable"},
		{domain.ErrAttemptNotFound, http.StatusNotFound, "attempt_not_found", "https://api.zoikosuite.com/problems/attempt-not-found"},
		{errors.New("db down"), http.StatusServiceUnavailable, "store_unavailable", "https://api.zoikosuite.com/problems/store-unavailable"},
	} {
		w := httptest.NewRecorder()
		h.writeEngineResult(w, a, nil, c.err)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != c.status || w.Header().Get("Content-Type") != "application/problem+json" ||
			body["code"] != c.code || body["error"] != c.code || body["type"] != c.typ || body["detail"] == nil {
			t.Errorf("%v: %d %v", c.err, w.Code, body)
		}
		if retry := c.status == http.StatusTooManyRequests || c.status == http.StatusServiceUnavailable; body["retryable"] != retry {
			t.Errorf("%v: retryable = %v", c.err, body["retryable"])
		}
	}
	// An unresolved send is not a refusal: the attempt honestly stays pending.
	w := httptest.NewRecorder()
	h.writeEngineResult(w, a, nil, providers.ErrUnresolved)
	if w.Code != http.StatusAccepted || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("unresolved: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
}

// writeError's split: a code stays the code with no detail; a sentence is the
// detail under the status's code.
func TestTR18b2c_WriteErrorSplitsCodeFromSentence(t *testing.T) {
	w := httptest.NewRecorder()
	writeError(w, http.StatusServiceUnavailable, "store_unavailable")
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if _, has := body["detail"]; has || body["code"] != "store_unavailable" || body["error"] != "store_unavailable" {
		t.Errorf("a code is not a detail: %v", body)
	}
	w = httptest.NewRecorder()
	writeError(w, http.StatusBadRequest, "reason is required")
	body = nil
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["detail"] != "reason is required" || body["code"] != "invalid_request" {
		t.Errorf("a sentence is the detail: %v", body)
	}
}
