package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract/banking"
	"zoiko.io/identity-envelope/apicontract"
	"zoiko.io/payment-initiation-adapter-svc/internal/clients"
	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/handler"
	"zoiko.io/payment-initiation-adapter-svc/internal/middleware"
	"zoiko.io/payment-initiation-adapter-svc/internal/provideradapter"
)

// TR-18b2c (B19): every refusal is an RFC 9457 problem document; a payment
// that no longer matches its authorization is PAYMENT_SUBJECT_CHANGED, an
// attempt whose outcome is unknown is PAYMENT_OUTCOME_UNKNOWN, and a payer
// account treasury-svc does not vouch for is BANK_ACCOUNT_UNVERIFIED.

// withIDs mounts the router behind the request-id and capture middlewares, as
// cmd/server does, and sends the request with known ids.
func sendWithIDs(t *testing.T, r http.Handler, method, path string, body any, tenantID, principalID string) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	if body == nil {
		raw = nil
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	if principalID != "" {
		req.Header.Set("X-Principal-Id", principalID)
	}
	if tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}
	req.Header.Set("X-Request-Id", "req-18b2c-0001")
	req.Header.Set("X-Correlation-ID", "corr-18b2c")
	w := httptest.NewRecorder()
	apicontract.RequestID(apicontract.CaptureRequest(r)).ServeHTTP(w, req)
	return w
}

func problemOf(t *testing.T, w *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if w.Code != status || w.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("want %d problem+json, got %d %q: %s", status, w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if body["code"] != code || body["error"] != code || body["status"] != float64(status) ||
		body["request_id"] != "req-18b2c-0001" || body["correlation_id"] != "corr-18b2c" ||
		body["instance"] != "urn:zoikosuite:problem:req-18b2c-0001" || w.Header().Get("X-Request-Id") != "req-18b2c-0001" {
		t.Fatalf("want code %s with the request's ids: %v", code, body)
	}
	return body
}

func wantType(t *testing.T, body map[string]any, pt banking.ProblemType) {
	t.Helper()
	if body["type"] != pt.URI() || body["title"] != pt.Title() {
		t.Fatalf("want %s: %v", pt, body)
	}
}

func TestTR18b2c_AFingerprintMismatchIsPaymentSubjectChanged(t *testing.T) {
	st := newStubStore()
	r := newTestRouterFull(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{}, &stubAuthorization{err: domain.ErrAuthorizationFingerprintMismatch})
	w := sendWithIDs(t, r, http.MethodPost, "/bnk06/attempts/", newAuthorizationSourceReq("idem-18b2c-1"), testTenant, "principal-initiator")
	body := problemOf(t, w, http.StatusUnprocessableEntity, "authorization_fingerprint_mismatch")
	wantType(t, body, banking.ProblemPaymentSubjectChanged)
	if body["detail"] != domain.ErrAuthorizationFingerprintMismatch.Error() || len(st.attempts) != 0 {
		t.Fatalf("%v attempts=%d", body, len(st.attempts))
	}
}

func TestTR18b2c_ADifferentPaymentIsPaymentSubjectChanged(t *testing.T) {
	st := newStubStore()
	r := allSourcesRouter(st)
	req := newPrepareReq("idem-18b2c-2", "invoice-payment")
	req.Amount = "499.99"
	body := problemOf(t, sendWithIDs(t, r, http.MethodPost, "/bnk06/attempts/", req, testTenant, "principal-initiator"),
		http.StatusUnprocessableEntity, "authorized_subject_mismatch")
	wantType(t, body, banking.ProblemPaymentSubjectChanged)
	if d, _ := body["detail"].(string); !strings.HasPrefix(d, "the payment does not match what was authorized: ") || len(st.attempts) != 0 {
		t.Fatalf("%v", body)
	}
}

func TestTR18b2c_APayerAccountTreasuryRefusesIsBankAccountUnverified(t *testing.T) {
	r := newTestRouterWithTreasury(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{err: clients.ErrPayerAccountNotEligible})
	body := problemOf(t, sendWithIDs(t, r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-18b2c-3", "invoice-payment"), testTenant, "principal-initiator"),
		http.StatusUnprocessableEntity, "payer_account_unverified")
	wantType(t, body, banking.ProblemBankAccountUnverified)
}

// pendingUnknown prepares an attempt and sends it into PENDING_UNKNOWN.
func pendingUnknown(t *testing.T, st *stubStore) (http.Handler, *domain.PaymentInitiationAttempt) {
	t.Helper()
	r := newTestRouter(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-18b2c-pu", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatalf("setup: %s", st.attempts[a.AttemptID].Status)
	}
	return r, a
}

// Every command but resolution and quarantine, on an attempt whose outcome is
// unknown: PAYMENT_OUTCOME_UNKNOWN, and the attempt is left as it was.
func TestTR18b2c_AnUnknownOutcomeIsPaymentOutcomeUnknown(t *testing.T) {
	for cmd, code := range map[string]string{
		"submit": "payment_outcome_unknown",
		"cancel": "payment_outcome_unknown",
		// The legacy path's own refusal keeps its code and now carries the type.
		"retry": "unknown_outcome_requires_resolution",
	} {
		st := newStubStore()
		r, a := pendingUnknown(t, st)
		body := problemOf(t, sendWithIDs(t, r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/"+cmd, nil, testTenant, "principal-initiator"),
			http.StatusConflict, code)
		wantType(t, body, banking.ProblemPaymentOutcomeUnknown)
		if d, _ := body["detail"].(string); d == "" || st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
			t.Errorf("%s: %v status=%s", cmd, body, st.attempts[a.AttemptID].Status)
		}
	}
}

// An attempt still leaving is in flight; a step the lifecycle does not allow
// is an invalid transition. Neither is "outcome unknown".
func TestTR18b2c_OtherStateConflicts(t *testing.T) {
	cases := []struct {
		status domain.AttemptStatus
		cmd    string
		code   string
		detail string
	}{
		{domain.StatusSubmitting, "submit", "attempt_in_flight", "the attempt is being sent; its outcome is not known yet"},
		{domain.StatusSubmitting, "cancel", "attempt_in_flight", "the attempt is being sent; its outcome is not known yet"},
		{domain.StatusSubmitting, "retry", "attempt_in_flight", "the attempt is being sent; its outcome is not known yet"},
		{domain.StatusSubmitting, "quarantine", "attempt_in_flight", "the attempt is being sent; its outcome is not known yet"},
		{domain.StatusSubmitted, "submit", "invalid_transition", "attempt is not in a submittable state"},
		{domain.StatusSubmitted, "cancel", "invalid_transition", "attempt has already been submitted and can no longer be cancelled"},
		{domain.StatusSubmitted, "retry", "invalid_transition", "attempt is not in a retryable (PENDING_UNKNOWN) state"},
		{domain.StatusSubmitted, "quarantine", "invalid_transition", "attempt is not in a quarantinable state"},
		{domain.StatusPrepared, "retry", "invalid_transition", "attempt is not in a retryable (PENDING_UNKNOWN) state"},
	}
	for _, c := range cases {
		st := newStubStore()
		r := newTestRouter(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter())
		a := prepareAttempt(t, r, newPrepareReq("idem-18b2c-st", "invoice-payment"))
		st.attempts[a.AttemptID].Status = c.status
		body := problemOf(t, sendWithIDs(t, r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/"+c.cmd,
			map[string]any{"reason": "r"}, testTenant, "principal-initiator"), http.StatusConflict, c.code)
		if body["detail"] != c.detail || body["type"] != "https://api.zoikosuite.com/problems/"+strings.ReplaceAll(c.code, "_", "-") {
			t.Errorf("%s from %s: %v", c.cmd, c.status, body)
		}
		if st.attempts[a.AttemptID].Status != c.status {
			t.Errorf("%s from %s changed the attempt to %s", c.cmd, c.status, st.attempts[a.AttemptID].Status)
		}
	}
}

func TestTR18b2c_ASentenceBecomesTheDetailAndIdentityIsChecked(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	body := problemOf(t, sendWithIDs(t, r, http.MethodPost, "/bnk06/attempts/", map[string]any{}, testTenant, "principal-initiator"),
		http.StatusBadRequest, "invalid_request")
	if body["detail"] != "legal_entity_id, payer_account_ref, payee_ref, positive amount and currency are required" {
		t.Errorf("%v", body)
	}
	problemOf(t, sendWithIDs(t, r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-18b2c-id", "x"), testTenant, ""),
		http.StatusUnauthorized, "identity_missing")
	problemOf(t, sendWithIDs(t, r, http.MethodGet, "/v1/control-populations/payment-attempts?legal_entity_id=x", nil, "", "principal-initiator"),
		http.StatusUnauthorized, "missing_tenant_scope")
	problemOf(t, sendWithIDs(t, r, http.MethodGet, "/v1/control-populations/nothing", nil, testTenant, "principal-initiator"),
		http.StatusNotFound, "control_population_not_found")
}

// racingStore changes the attempt between the handler's read and its write, as
// a concurrent submit does.
type racingStore struct{ *stubStore }

func (s racingStore) CancelAttempt(ctx context.Context, attemptID, principalID string) (*domain.PaymentInitiationAttempt, error) {
	s.attempts[attemptID].Status = domain.StatusSubmitted
	return s.stubStore.CancelAttempt(ctx, attemptID, principalID)
}

func (s racingStore) QuarantineAttempt(ctx context.Context, attemptID string, req domain.QuarantineRequest, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	s.attempts[attemptID].Status = domain.StatusSubmitted
	return s.stubStore.QuarantineAttempt(ctx, attemptID, req, principalID, correlationID)
}

func TestTR18b2c_ALostRaceIsAnInvalidTransition(t *testing.T) {
	for cmd, detail := range map[string]string{
		"cancel":     "attempt has already been submitted and can no longer be cancelled",
		"quarantine": "attempt is not in a quarantinable state",
	} {
		st := newStubStore()
		h := handler.New(racingStore{st}, &stubAuthz{}, provideradapter.NewStubProviderAdapter(), &stubTreasury{}, &stubAuthorization{}, zap.NewNop()).
			WithStubProviderAllowed(true).WithCurrency(&stubCurrency{})
		r := chi.NewRouter()
		r.Use(middleware.TenantContext())
		handler.RegisterRoutes(r, h)
		a := prepareAttempt(t, r, newPrepareReq("idem-18b2c-race", "invoice-payment"))
		body := problemOf(t, sendWithIDs(t, r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/"+cmd, map[string]any{"reason": "r"}, testTenant, "principal-initiator"),
			http.StatusConflict, "invalid_transition")
		if body["detail"] != detail {
			t.Errorf("%s: %v", cmd, body)
		}
	}
}
