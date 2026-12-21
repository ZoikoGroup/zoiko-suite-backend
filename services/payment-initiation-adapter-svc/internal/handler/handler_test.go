package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	authzpkg "zoiko.io/payment-initiation-adapter-svc/internal/authz"
	"zoiko.io/payment-initiation-adapter-svc/internal/clients"
	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/handler"
	"zoiko.io/payment-initiation-adapter-svc/internal/middleware"
	"zoiko.io/payment-initiation-adapter-svc/internal/provideradapter"
)

// ── stub authz ───────────────────────────────────────────────────────────────

type stubAuthz struct {
	deny bool
	err  error // an outage of authorization-svc (tracker PY-03 failure tests)

	mu      sync.Mutex
	checked []string // the actions checked, in order (tracker PY-03: which permission each route requires)
}

func (a *stubAuthz) CheckAllowed(_ context.Context, _, _, action string) error {
	a.mu.Lock()
	a.checked = append(a.checked, action)
	a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	if a.deny {
		return authzpkg.ErrAuthorizationDenied
	}
	return nil
}

// ── stub treasury client ─────────────────────────────────────────────────────
//
// Defaults to "eligible" so every pre-existing test (none of which is
// about BNK-06's treasury-svc verification) keeps working unchanged.
// Tests that specifically exercise the real verification set err.

// stubCurrency stands in for currency-registry-svc. units defaults to 2
// (USD's real minor-unit count) when unset, matching every existing test's
// currency "USD" — so chaining .WithCurrency(&stubCurrency{}) in place of
// no currency client changes nothing about what those tests already
// asserted. A test exercising a different currency's precision sets units
// explicitly.
type stubCurrency struct {
	units int
	err   error
}

func (c *stubCurrency) MinorUnits(_ context.Context, _ string, _ time.Time) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	if c.units == 0 {
		return 2, nil
	}
	return c.units, nil
}

// testSubject is what every stub upstream authorizes by default: exactly newPrepareReq's payment
// (tracker PY-01 binds the attempt to it). Tests that vary the amount or currency pass their own.
func testSubject() *domain.AuthorizedSubject {
	return &domain.AuthorizedSubject{
		LegalEntityID: testLegalEntity, PayerAccountRef: "payer-acct-1", PayeeRef: "payee-1", Amount: "500", Currency: "USD",
	}
}

type stubTreasury struct {
	err            error
	fingerprintErr error
	subject        *domain.AuthorizedSubject
}

func (t *stubTreasury) VerifyPayerAccount(_ context.Context, _, _, _, _, _ string) error {
	return t.err
}

// AuthorizedTransferSubject (Wave 11b, PY-01) uses its own fingerprintErr field rather than
// reusing err, so the payer-account tests and the transfer tests stay independent.
func (t *stubTreasury) AuthorizedTransferSubject(_ context.Context, _, _, _ string) (*domain.AuthorizedSubject, error) {
	if t.fingerprintErr != nil {
		return nil, t.fingerprintErr
	}
	if t.subject != nil {
		return t.subject, nil
	}
	return testSubject(), nil
}

// ── stub authorization client ────────────────────────────────────────────────
//
// Defaults to "authorizes exactly newPrepareReq's payment". Tests that exercise the real
// verification set err or subject.

type stubAuthorization struct {
	err     error
	subject *domain.AuthorizedSubject
	byID    map[string]*domain.AuthorizedSubject // per authorization id, when a test needs several
}

func (a *stubAuthorization) AuthorizedSubject(_ context.Context, _, _, authorizationID, _, _ string) (*domain.AuthorizedSubject, error) {
	if a.err != nil {
		return nil, a.err
	}
	if s, ok := a.byID[authorizationID]; ok {
		return s, nil
	}
	if a.subject != nil {
		return a.subject, nil
	}
	return testSubject(), nil
}

// authorizing returns a stub AP-10 that authorizes newPrepareReq's payment with this amount and
// currency instead.
func authorizing(amount, currency string) *stubAuthorization {
	s := testSubject()
	s.Amount, s.Currency = domain.Decimal(amount), currency
	return &stubAuthorization{subject: s}
}

// ── test harness ─────────────────────────────────────────────────────────────
//
// These tests use the REAL provideradapter.StubProviderAdapter (not a
// second, separate test double) — its own documented, deterministic
// behavior IS the thing under test here, same as any other real dependency
// in this service.

const testTenant = "tenant-bnk06-1"
const testLegalEntity = "le-bnk06-1"

func newTestRouter(st *stubStore, az *stubAuthz, provider *provideradapter.StubProviderAdapter) chi.Router {
	return newTestRouterWithTreasury(st, az, provider, &stubTreasury{})
}

func newTestRouterWithTreasury(st *stubStore, az *stubAuthz, provider *provideradapter.StubProviderAdapter, treasury *stubTreasury) chi.Router {
	return newTestRouterFull(st, az, provider, treasury, &stubAuthorization{})
}

func newTestRouterFull(st *stubStore, az *stubAuthz, provider *provideradapter.StubProviderAdapter, treasury *stubTreasury, authorization *stubAuthorization) chi.Router {
	logger := zap.NewNop()
	h := handler.New(st, az, provider, treasury, authorization, logger).WithStubProviderAllowed(true).WithCurrency(&stubCurrency{})
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, h)
	return r
}

func doRequestAs(r http.Handler, method, path string, body interface{}, tenantID, principalID string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", principalID)
	if tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doRequest(r http.Handler, method, path string, body interface{}, tenantID string) *httptest.ResponseRecorder {
	return doRequestAs(r, method, path, body, tenantID, "principal-initiator")
}

// newPrepareReq is an AP-10-sourced attempt the default stubAuthorization authorizes exactly.
func newPrepareReq(idempotencyKey, paymentRef string) domain.PrepareAttemptRequest {
	return domain.PrepareAttemptRequest{
		LegalEntityID: testLegalEntity, SourceReference: "run-instruction-1", AuthorizationFingerprint: "fp-abc",
		AuthorizationID: "auth-1", AuthorizationSource: domain.AuthorizationSourcePaymentAuthorization,
		PayerAccountRef: "payer-acct-1", PayeeRef: "payee-1", Amount: "500", Currency: "USD",
		ExecutionDate: time.Now().UTC().Add(24 * time.Hour), PaymentReference: paymentRef,
		PayerAccountVerified: true, IdempotencyKey: idempotencyKey,
	}
}

func prepareAttempt(t *testing.T, r http.Handler, req domain.PrepareAttemptRequest) *domain.PaymentInitiationAttempt {
	t.Helper()
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", req, testTenant)
	if w.Code != http.StatusCreated {
		t.Fatalf("prepareAttempt: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var a domain.PaymentInitiationAttempt
	_ = json.Unmarshal(w.Body.Bytes(), &a)
	return &a
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestPrepareAttempt_Prepared(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-1", "invoice-payment"))
	if a.Status != domain.StatusPrepared {
		t.Fatalf("expected PREPARED, got %s", a.Status)
	}
}

func TestPrepareAttempt_NotVerified_Rejected(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	req := newPrepareReq("idem-2", "invoice-payment")
	req.PayerAccountVerified = false
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", req, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 unverified account, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_TreasuryRejectsAccount_Returns422 proves
// PayerAccountVerified alone is no longer sufficient — a caller can set
// it to true, but if treasury-svc's real BNK-01 record says the account
// isn't ACTIVE/ownership-verified, PrepareAttempt must still refuse.
func TestPrepareAttempt_TreasuryRejectsAccount_Returns422(t *testing.T) {
	r := newTestRouterWithTreasury(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{err: clients.ErrPayerAccountNotEligible})
	req := newPrepareReq("idem-treasury-1", "invoice-payment")
	// PayerAccountVerified is still (falsely) asserted true by the caller.
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", req, testTenant)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 when treasury-svc says the account isn't eligible, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_TreasuryUnavailable_FailsClosed proves an
// unreachable treasury-svc blocks the attempt rather than silently
// trusting the caller's flag.
func TestPrepareAttempt_TreasuryUnavailable_FailsClosed(t *testing.T) {
	r := newTestRouterWithTreasury(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{err: clients.ErrPayerAccountUnavailable})
	req := newPrepareReq("idem-treasury-2", "invoice-payment")
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", req, testTenant)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when treasury-svc is unreachable, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_TreasuryVerifies_Succeeds is the positive control:
// a real, ACTIVE, ownership-verified account still succeeds.
func TestPrepareAttempt_TreasuryVerifies_Succeeds(t *testing.T) {
	r := newTestRouterWithTreasury(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{})
	a := prepareAttempt(t, r, newPrepareReq("idem-treasury-3", "invoice-payment"))
	if a.Status != domain.StatusPrepared {
		t.Fatalf("expected PREPARED, got %s", a.Status)
	}
}

// ── Wave 11a: authorization fingerprint verification ─────────────────────────

func newAuthorizationSourceReq(idempotencyKey string) domain.PrepareAttemptRequest {
	req := newPrepareReq(idempotencyKey, "invoice-payment")
	req.AuthorizationSource = domain.AuthorizationSourcePaymentAuthorization
	req.AuthorizationID = "auth-1"
	req.AuthorizationFingerprint = "sha256:real-fingerprint"
	return req
}

// TestPrepareAttempt_AuthorizationSourceRequiresFingerprintAndID proves a
// caller declaring AuthorizationSourcePaymentAuthorization cannot omit
// either the fingerprint or the ID it's supposed to verify against — both
// are required together, not silently accepted as an unverified attempt.
func TestPrepareAttempt_AuthorizationSourceRequiresFingerprintAndID(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())

	missingFingerprint := newAuthorizationSourceReq("idem-auth-1")
	missingFingerprint.AuthorizationFingerprint = ""
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", missingFingerprint, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with a missing fingerprint, got %d: %s", w.Code, w.Body.String())
	}

	missingID := newAuthorizationSourceReq("idem-auth-2")
	missingID.AuthorizationID = ""
	w = doRequest(r, http.MethodPost, "/bnk06/attempts/", missingID, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with a missing authorization_id, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_AuthorizationFingerprintMismatch_Returns422 is the
// real proof of Wave 11a: a caller-supplied fingerprint that doesn't
// match payment-authorization-svc's live record is rejected, not stored
// and trusted.
func TestPrepareAttempt_AuthorizationFingerprintMismatch_Returns422(t *testing.T) {
	r := newTestRouterFull(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{}, &stubAuthorization{err: domain.ErrAuthorizationFingerprintMismatch})
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newAuthorizationSourceReq("idem-auth-3"), testTenant)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on a fingerprint mismatch, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_AuthorizationServiceUnavailable_FailsClosed proves an
// unreachable payment-authorization-svc blocks the attempt rather than
// silently trusting the caller-supplied fingerprint.
func TestPrepareAttempt_AuthorizationServiceUnavailable_FailsClosed(t *testing.T) {
	r := newTestRouterFull(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{}, &stubAuthorization{err: domain.ErrAuthorizationServiceUnavailable})
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newAuthorizationSourceReq("idem-auth-4"), testTenant)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when payment-authorization-svc is unreachable, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_AuthorizationFingerprintVerified_Succeeds is the
// positive control: a real, matching fingerprint still succeeds.
func TestPrepareAttempt_AuthorizationFingerprintVerified_Succeeds(t *testing.T) {
	r := newTestRouterFull(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{}, &stubAuthorization{})
	a := prepareAttempt(t, r, newAuthorizationSourceReq("idem-auth-5"))
	if a.Status != domain.StatusPrepared {
		t.Fatalf("expected PREPARED, got %s", a.Status)
	}
	if a.AuthorizationID != "auth-1" {
		t.Fatalf("expected authorization_id to be persisted, got %q", a.AuthorizationID)
	}
}

// TestPrepareAttempt_EmptySource_Refused: the old carve-out (no AuthorizationSource, no check at
// all) is closed (tracker PY-01). Omitting the source can no longer skip verification.
func TestPrepareAttempt_EmptySource_Refused(t *testing.T) {
	st := newStubStore()
	r := newTestRouterFull(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter(), &stubTreasury{}, &stubAuthorization{})
	req := newPrepareReq("idem-auth-6", "invoice-payment")
	req.AuthorizationSource, req.AuthorizationID, req.AuthorizationFingerprint = "", "", ""
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", req, testTenant)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "authorization_source is required") {
		t.Fatalf("expected 400 for an attempt naming no authorization source, got %d: %s", w.Code, w.Body.String())
	}
	if len(st.attempts) != 0 {
		t.Fatal("an attempt was stored without an authorization source")
	}
}

// TestPrepareAttempt_UnrecognizedSource_Rejected proves a non-empty,
// non-recognized AuthorizationSource is refused (400) rather than
// silently trusted like the empty case above.
func TestPrepareAttempt_UnrecognizedSource_Rejected(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	req := newPrepareReq("idem-auth-7", "invoice-payment")
	req.AuthorizationSource = "SOME_OTHER_SERVICE"
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", req, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an unrecognized authorization_source, got %d: %s", w.Code, w.Body.String())
	}
}

// ── Wave 11b: BNK-09 treasury transfer fingerprint verification ─────────────

func newTreasurySourceReq(idempotencyKey string) domain.PrepareAttemptRequest {
	req := newPrepareReq(idempotencyKey, "treasury-transfer-payment")
	req.AuthorizationSource = domain.AuthorizationSourceTreasury
	req.AuthorizationID = "transfer-1"
	req.AuthorizationFingerprint = "sha256:real-transfer-fingerprint"
	return req
}

// TestPrepareAttempt_TreasurySourceRequiresFingerprintAndID mirrors
// TestPrepareAttempt_AuthorizationSourceRequiresFingerprintAndID for the
// treasury path.
func TestPrepareAttempt_TreasurySourceRequiresFingerprintAndID(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())

	missingFingerprint := newTreasurySourceReq("idem-treasury-fp-1")
	missingFingerprint.AuthorizationFingerprint = ""
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", missingFingerprint, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with a missing fingerprint, got %d: %s", w.Code, w.Body.String())
	}

	missingID := newTreasurySourceReq("idem-treasury-fp-2")
	missingID.AuthorizationID = ""
	w = doRequest(r, http.MethodPost, "/bnk06/attempts/", missingID, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with a missing authorization_id, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_TreasuryFingerprintMismatch_Returns422 is the real
// proof of Wave 11b: a caller-supplied fingerprint that doesn't match
// treasury-svc's live GetTreasuryTransferFingerprint record is rejected,
// not stored and trusted — closing the exact carve-out Wave 11a left open.
func TestPrepareAttempt_TreasuryFingerprintMismatch_Returns422(t *testing.T) {
	r := newTestRouterFull(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{fingerprintErr: domain.ErrTreasuryFingerprintMismatch}, &stubAuthorization{})
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newTreasurySourceReq("idem-treasury-fp-3"), testTenant)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on a treasury fingerprint mismatch, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_TreasuryFingerprintServiceUnavailable_FailsClosed
// proves an unreachable treasury-svc blocks the attempt rather than
// silently trusting the caller-supplied fingerprint.
func TestPrepareAttempt_TreasuryFingerprintServiceUnavailable_FailsClosed(t *testing.T) {
	r := newTestRouterFull(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{fingerprintErr: clients.ErrTransferFingerprintUnavailable}, &stubAuthorization{})
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newTreasurySourceReq("idem-treasury-fp-4"), testTenant)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when treasury-svc is unreachable, got %d: %s", w.Code, w.Body.String())
	}
}

// TestPrepareAttempt_TreasuryFingerprintVerified_Succeeds is the positive
// control: a real, matching treasury transfer fingerprint still succeeds.
func TestPrepareAttempt_TreasuryFingerprintVerified_Succeeds(t *testing.T) {
	r := newTestRouterFull(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{}, &stubAuthorization{})
	a := prepareAttempt(t, r, newTreasurySourceReq("idem-treasury-fp-5"))
	if a.Status != domain.StatusPrepared {
		t.Fatalf("expected PREPARED, got %s", a.Status)
	}
	if a.AuthorizationSource != domain.AuthorizationSourceTreasury {
		t.Fatalf("expected authorization_source to be persisted as %q, got %q", domain.AuthorizationSourceTreasury, a.AuthorizationSource)
	}
}

// TestPrepareAttempt_DuplicateIdempotencyKey_ReturnsExisting is the
// structural fix for "provider timeout triggers new payment ID": a repeat
// prepare with the same key never creates a second row.
func TestPrepareAttempt_DuplicateIdempotencyKey_ReturnsExisting(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	first := prepareAttempt(t, r, newPrepareReq("idem-3", "invoice-payment"))

	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-3", "invoice-payment"), testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 idempotent replay, got %d: %s", w.Code, w.Body.String())
	}
	var second domain.PaymentInitiationAttempt
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	if second.AttemptID != first.AttemptID {
		t.Fatalf("expected the SAME attempt ID on a duplicate prepare, got a different one")
	}
}

func TestSubmitAttempt_Submitted(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-4", "invoice-payment"))

	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 submitting, got %d: %s", w.Code, w.Body.String())
	}
	var submitted domain.PaymentInitiationAttempt
	_ = json.Unmarshal(w.Body.Bytes(), &submitted)
	if submitted.Status != domain.StatusSubmitted || submitted.ProviderRequestID == "" {
		t.Fatalf("expected SUBMITTED with a provider_request_id, got %+v", submitted)
	}
}

// TestSubmitAttempt_Timeout_PendingUnknown is the literal enforcement of
// "UNKNOWN is a first-class financial state": a timeout must never become
// Rejected.
func TestSubmitAttempt_Timeout_PendingUnknown(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-5", "SIMULATE_TIMEOUT-invoice-payment"))

	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var updated domain.PaymentInitiationAttempt
	_ = json.Unmarshal(w.Body.Bytes(), &updated)
	if updated.Status != domain.StatusPendingUnknown {
		t.Fatalf("expected PENDING_UNKNOWN on timeout, got %s", updated.Status)
	}
}

func TestSubmitAttempt_Rejected(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-6", "SIMULATE_REJECT-invoice-payment"))

	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var updated domain.PaymentInitiationAttempt
	_ = json.Unmarshal(w.Body.Bytes(), &updated)
	if updated.Status != domain.StatusRejectedBeforeSubmission || updated.RejectionReason == "" {
		t.Fatalf("expected REJECTED_BEFORE_SUBMISSION with a reason, got %+v", updated)
	}
}

// TestRetrySameAttempt_ReusesSameAttemptID is the structural fix for
// "provider timeout triggers new payment ID."
func TestRetrySameAttempt_ReusesSameAttemptID(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-7", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)

	// ZS-FIN-CTO-003 P0 containment: the legacy path cannot ask the provider, so an unknown outcome is never resent;
	// it is resolved from provider evidence by two people (PY-03). The attempt is left as it was.
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/retry", nil, testTenant)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"unknown_outcome_requires_resolution"`) {
		t.Fatalf("expected 409 unknown_outcome_requires_resolution, got %d: %s", w.Code, w.Body.String())
	}
	g := doRequest(r, http.MethodGet, "/bnk06/attempts/"+a.AttemptID, nil, testTenant)
	var still domain.PaymentInitiationAttempt
	_ = json.Unmarshal(g.Body.Bytes(), &still)
	if still.AttemptID != a.AttemptID || still.Status != domain.StatusPendingUnknown {
		t.Fatalf("attempt after a refused retry: %+v", still)
	}
}

func TestCancelBeforeSubmission(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-8", "invoice-payment"))

	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/cancel", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 cancelling, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCancelBeforeSubmission_AlreadySubmitted_Rejected(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-9", "invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)

	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/cancel", nil, testTenant)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 already submitted, got %d: %s", w.Code, w.Body.String())
	}
}

func TestResolveAmbiguousSubmission(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-10", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)

	// PY-03: with its evidence and provider reference, proposed by someone other than the payment's creator and
	// confirmed by a second person (P1).
	w := doRequestAs(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/resolve-ambiguous",
		domain.ResolveAmbiguousRequest{ResolvedStatus: domain.StatusSubmitted, Note: "confirmed via bank statement",
			EvidenceRef: "statement-line:2026-12-18:17", ProviderRef: "PRV-1"}, testTenant, "principal-ops-resolver")
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 proposing, got %d: %s", w.Code, w.Body.String())
	}
	var proposal domain.ResolutionProposal
	_ = json.Unmarshal(w.Body.Bytes(), &proposal)
	w = doRequestAs(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/resolution-proposals/"+proposal.ProposalID+"/confirm",
		nil, testTenant, "principal-ops-reviewer")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 confirming, got %d: %s", w.Code, w.Body.String())
	}
	var resolved domain.PaymentInitiationAttempt
	_ = json.Unmarshal(w.Body.Bytes(), &resolved)
	if resolved.Status != domain.StatusSubmitted {
		t.Fatalf("expected resolved to SUBMITTED, got %s", resolved.Status)
	}
}

func TestQuarantineAttempt(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-11", "invoice-payment"))

	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/quarantine",
		domain.QuarantineRequest{Reason: "payer account flagged for review"}, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 quarantining, got %d: %s", w.Code, w.Body.String())
	}
}

func TestGetPaymentAttempt_NotFound(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	w := doRequest(r, http.MethodGet, "/bnk06/attempts/does-not-exist", nil, testTenant)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

// TestListPaymentAttempts_RequiresLegalEntityAndReadPermission is
// SPEC_DEVIATIONS A1's authorization proof: no principal is 401, no
// legal_entity_id is 400 before the store is ever touched, and a denied
// PAYMENT_ATTEMPT_READ is 403.
func TestListPaymentAttempts_RequiresLegalEntityAndReadPermission(t *testing.T) {
	az := &stubAuthz{}
	r := newTestRouter(newStubStore(), az, provideradapter.NewStubProviderAdapter())
	prepareAttempt(t, r, newPrepareReq("idem-list-authz", "invoice-payment"))

	req := httptest.NewRequest(http.MethodGet, "/bnk06/attempts/?legal_entity_id="+testLegalEntity, nil)
	req.Header.Set("X-Tenant-Id", testTenant)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("without X-Principal-Id: expected 401, got %d: %s", w.Code, w.Body.String())
	}

	w = doRequest(r, http.MethodGet, "/bnk06/attempts/", nil, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("without legal_entity_id: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	az.deny = true
	w = doRequest(r, http.MethodGet, "/bnk06/attempts/?legal_entity_id="+testLegalEntity, nil, testTenant)
	if w.Code != http.StatusForbidden {
		t.Fatalf("without PAYMENT_ATTEMPT_READ: expected 403, got %d: %s", w.Code, w.Body.String())
	}
}

// TestListPaymentAttempts_ScopesByLegalEntityAndFiltersByStatus is the
// correctness proof: an attempt in a different legal entity never appears,
// and an explicit status filter excludes everything else.
func TestListPaymentAttempts_ScopesByLegalEntityAndFiltersByStatus(t *testing.T) {
	other := testSubject()
	other.LegalEntityID = "le-bnk06-other"
	r := newTestRouterFull(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(), &stubTreasury{},
		&stubAuthorization{byID: map[string]*domain.AuthorizedSubject{"auth-other": other}})
	inScope := prepareAttempt(t, r, newPrepareReq("idem-list-1", "invoice-payment"))
	prepareAttempt(t, r, newPrepareReq("idem-list-2", "invoice-payment"))
	otherEntityReq := newPrepareReq("idem-list-other-entity", "invoice-payment")
	otherEntityReq.LegalEntityID = "le-bnk06-other"
	otherEntityReq.AuthorizationID = "auth-other"
	prepareAttempt(t, r, otherEntityReq)

	w := doRequest(r, http.MethodGet, "/bnk06/attempts/?legal_entity_id="+testLegalEntity, nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("list: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Items []domain.PaymentAttemptSummary `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("expected exactly the 2 attempts in %s, got %d: %s", testLegalEntity, len(resp.Items), w.Body.String())
	}
	for _, it := range resp.Items {
		if it.LegalEntityID != testLegalEntity {
			t.Fatalf("expected only %s's attempts, got one from %s", testLegalEntity, it.LegalEntityID)
		}
	}

	// Submit one of them so a status filter has something to distinguish.
	w = doRequest(r, http.MethodPost, "/bnk06/attempts/"+inScope.AttemptID+"/submit", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("submit: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	w = doRequest(r, http.MethodGet, "/bnk06/attempts/?legal_entity_id="+testLegalEntity+"&status=SUBMITTED", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("filtered list: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var filtered struct {
		Items []domain.PaymentAttemptSummary `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &filtered); err != nil {
		t.Fatalf("decode filtered response: %v", err)
	}
	if len(filtered.Items) != 1 || filtered.Items[0].AttemptID != inScope.AttemptID {
		t.Fatalf("expected exactly the one SUBMITTED attempt, got %+v", filtered.Items)
	}
}

// TestReadEndpoints_RequirePrincipalAndReadPermission proves every
// attempt-reading endpoint is closed to anonymous callers and to principals
// without PAYMENT_ATTEMPT_READ, not only the write commands.
func TestReadEndpoints_RequirePrincipalAndReadPermission(t *testing.T) {
	az := &stubAuthz{}
	r := newTestRouter(newStubStore(), az, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-read-authz", "invoice-payment"))
	paths := []string{
		"/bnk06/attempts/" + a.AttemptID,
		"/bnk06/attempts/" + a.AttemptID + "/receipt",
		"/bnk06/attempts/" + a.AttemptID + "/state",
		"/bnk06/attempts/" + a.AttemptID + "/evidence",
	}

	for _, path := range paths {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Tenant-Id", testTenant)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s without X-Principal-Id: expected 401, got %d: %s", path, w.Code, w.Body.String())
		}
	}

	az.deny = true
	for _, path := range paths {
		w := doRequest(r, http.MethodGet, path, nil, testTenant)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s without PAYMENT_ATTEMPT_READ: expected 403, got %d: %s", path, w.Code, w.Body.String())
		}
	}
}

// TestPrepareAttempt_CrossTenantIdempotencyKey_ReturnsConflict proves a
// platform-wide idempotency-key collision the caller's tenant cannot see is
// refused as a conflict instead of being reported as an unavailable store.
func TestPrepareAttempt_CrossTenantIdempotencyKey_ReturnsConflict(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	prepareAttempt(t, r, newPrepareReq("idem-cross-tenant", "invoice-payment"))

	w := doRequestAs(r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-cross-tenant", "invoice-payment"),
		"tenant-bnk06-other", "principal-other")
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for an idempotency_key owned by another tenant, got %d: %s", w.Code, w.Body.String())
	}
}

func TestPrepareAttempt_AuthorizationDenied(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{deny: true}, provideradapter.NewStubProviderAdapter())
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-12", "invoice-payment"), testTenant)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", w.Code, w.Body.String())
	}
}

// Tracker PY-02: when another caller has put the attempt in flight between this request's read and its claim, the handler answers
// 409 and the provider is never called; the attempt is left as the winner made it.
func TestSubmitAttempt_LostInFlightClaimSendsNothing(t *testing.T) {
	st := newStubStore()
	r := newTestRouter(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-py02", "invoice-payment"))
	st.beginErr = domain.ErrInvalidTransition

	w := doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
	}
	if got := st.attempts[a.AttemptID]; got.Status != domain.StatusPrepared || got.ProviderRequestID != "" {
		t.Fatalf("nothing may be sent or recorded by the loser: %+v", got)
	}
}
