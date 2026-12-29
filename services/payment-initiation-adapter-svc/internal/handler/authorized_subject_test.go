package handler_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payment-initiation-adapter-svc/internal/clients"
	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/handler"
	"zoiko.io/payment-initiation-adapter-svc/internal/middleware"
	"zoiko.io/payment-initiation-adapter-svc/internal/provideradapter"
)

// Tracker PY-01: a live approval's fingerprint is no longer enough. The attempt must be exactly the
// payment the approval covers; any protected field that differs is refused and nothing is stored.
func TestPrepareAttempt_SubjectMustBeTheAuthorizedPayment(t *testing.T) {
	for name, mutate := range map[string]func(*domain.PrepareAttemptRequest){
		"another payee":        func(r *domain.PrepareAttemptRequest) { r.PayeeRef = "attacker-payee" },
		"a larger amount":      func(r *domain.PrepareAttemptRequest) { r.Amount = "500.01" },
		"a smaller amount":     func(r *domain.PrepareAttemptRequest) { r.Amount = "499.99" },
		"another currency":     func(r *domain.PrepareAttemptRequest) { r.Currency = "GBP" },
		"another payer":        func(r *domain.PrepareAttemptRequest) { r.PayerAccountRef = "payer-acct-2" },
		"another legal entity": func(r *domain.PrepareAttemptRequest) { r.LegalEntityID = "le-bnk06-other" },
	} {
		for _, source := range []string{domain.AuthorizationSourcePaymentAuthorization, domain.AuthorizationSourceTreasury,
			domain.AuthorizationSourcePayroll, domain.AuthorizationSourceReceivables} {
			st := newStubStore()
			r := allSourcesRouter(st)
			req := newPrepareReq("idem-subject-"+source, "invoice-payment")
			req.AuthorizationSource = source
			mutate(&req)
			w := doRequest(r, http.MethodPost, "/bnk06/attempts/", req, testTenant)
			if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "does not match what was authorized") {
				t.Errorf("%s via %s: expected 422, got %d: %s", name, source, w.Code, w.Body.String())
			}
			if len(st.attempts) != 0 {
				t.Errorf("%s via %s: an attempt was stored", name, source)
			}
		}
	}
}

// The authorized date binds where the upstream approved one (AP-09's payment date, payroll's value date).
func TestPrepareAttempt_AuthorizedDateBinds(t *testing.T) {
	dated := testSubject()
	dated.ExecutionDate = "2001-01-01"
	st := newStubStore()
	r := newTestRouterFull(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter(), &stubTreasury{}, &stubAuthorization{subject: dated})
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-date", "invoice-payment"), testTenant)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "execution date") {
		t.Fatalf("expected 422 naming the execution date, got %d: %s", w.Code, w.Body.String())
	}
}

// A payee the authorized proposal does not pay at all.
func TestPrepareAttempt_PayeeNotInAuthorizedProposal(t *testing.T) {
	r := newTestRouterFull(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(), &stubTreasury{},
		&stubAuthorization{err: domain.ErrAuthorizedSubjectMismatch})
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-nopayee", "invoice-payment"), testTenant)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", w.Code, w.Body.String())
	}
}

// An upstream that answers without a subject cannot vouch for the payment: fail closed.
func TestPrepareAttempt_NilSubjectFailsClosed(t *testing.T) {
	h := handler.New(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(), &stubTreasury{}, nilAuthorization{}, zap.NewNop()).WithStubProviderAllowed(true).
		WithCurrency(&stubCurrency{})
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, h)
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-nil", "invoice-payment"), testTenant)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", w.Code, w.Body.String())
	}
}

type nilAuthorization struct{}

func (nilAuthorization) AuthorizedSubject(context.Context, string, string, string, string, string) (*domain.AuthorizedSubject, error) {
	return nil, nil
}

// ── AR-10 refunds ───────────────────────────────────────────────────────────

type stubReceivables struct {
	err     error
	subject *domain.AuthorizedSubject
}

func (s *stubReceivables) AuthorizedRefundSubject(_ context.Context, _, _, _, _ string) (*domain.AuthorizedSubject, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.subject != nil {
		return s.subject, nil
	}
	return testSubject(), nil
}

func allSourcesRouter(st *stubStore) chi.Router {
	h := handler.New(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter(), &stubTreasury{}, &stubAuthorization{}, zap.NewNop()).WithStubProviderAllowed(true).
		WithCurrency(&stubCurrency{}).WithPayroll(&stubPayroll{}).WithReceivables(&stubReceivables{})
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, h)
	return r
}

func receivablesRouter(rc clients.ReceivablesClient) chi.Router {
	h := handler.New(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(), &stubTreasury{}, &stubAuthorization{}, zap.NewNop()).WithStubProviderAllowed(true).
		WithCurrency(&stubCurrency{})
	if rc != nil {
		h.WithReceivables(rc)
	}
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, h)
	return r
}

func newRefundReq(key string) domain.PrepareAttemptRequest {
	req := newPrepareReq(key, "REFUND-rf-1")
	req.AuthorizationSource, req.AuthorizationID, req.AuthorizationFingerprint = domain.AuthorizationSourceReceivables, "rf-1", "approved-hash"
	return req
}

func TestPrepareAttempt_ReceivablesSource(t *testing.T) {
	a := prepareAttempt(t, receivablesRouter(&stubReceivables{}), newRefundReq("idem-ar-1"))
	if a.Status != domain.StatusPrepared || a.AuthorizationSource != domain.AuthorizationSourceReceivables {
		t.Fatalf("expected a PREPARED refund attempt, got %s / %q", a.Status, a.AuthorizationSource)
	}
	w := doRequest(receivablesRouter(&stubReceivables{err: domain.ErrRefundFingerprintMismatch}), http.MethodPost, "/bnk06/attempts/", newRefundReq("idem-ar-2"), testTenant)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on a refund mismatch, got %d: %s", w.Code, w.Body.String())
	}
	w = doRequest(receivablesRouter(&stubReceivables{err: clients.ErrRefundSubjectUnavailable}), http.MethodPost, "/bnk06/attempts/", newRefundReq("idem-ar-3"), testTenant)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when accounts-receivable-svc is unreachable, got %d: %s", w.Code, w.Body.String())
	}
	bad := newRefundReq("idem-ar-4")
	bad.AuthorizationFingerprint = ""
	if w := doRequest(receivablesRouter(&stubReceivables{}), http.MethodPost, "/bnk06/attempts/", bad, testTenant); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with a missing fingerprint, got %d", w.Code)
	}
	w = doRequest(receivablesRouter(nil), http.MethodPost, "/bnk06/attempts/", newRefundReq("idem-ar-5"), testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when the receivables source is not enabled, got %d: %s", w.Code, w.Body.String())
	}
}

// The payer account must belong to the attempt's legal entity (treasury-svc's own record).
func TestPrepareAttempt_PayerAccountOfAnotherEntityRefused(t *testing.T) {
	r := newTestRouterWithTreasury(newStubStore(), &stubAuthz{}, provideradapter.NewStubProviderAdapter(),
		&stubTreasury{err: clients.ErrPayerAccountNotEligible})
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-le", "invoice-payment"), testTenant)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "owned by this legal entity") {
		t.Fatalf("expected 422, got %d: %s", w.Code, w.Body.String())
	}
}

// The store's one-live-attempt-per-authorized-payment refusal reaches the caller as 409.
func TestPrepareAttempt_AuthorizedSubjectInFlight_Is409(t *testing.T) {
	st := newStubStore()
	st.prepareErr = domain.ErrAuthorizedSubjectInFlight
	r := newTestRouter(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	w := doRequest(r, http.MethodPost, "/bnk06/attempts/", newPrepareReq("idem-inflight", "invoice-payment"), testTenant)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
	}
}
