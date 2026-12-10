package handler_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/close"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// BR-17h, CTO directive D3.2: the certification of a governed successor needs a fresh period authorization.

func successorRouter(s *stubStore, sup *stubSupersession, auth domain.PeriodAuthorizer) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubLedger{}, nil, close.Client(&stubClose{}), zap.NewNop()).
		WithBookSource(&stubBook{}).WithAccountRegistry(&stubRegistry{}).WithGovernedSupersession(sup, auth)
	handler.RegisterRoutes(r, h)
	return r
}

const certifyPath = "/v1/reconciliation-runs/run-1/certify"

func governedSuccessor() *stubSupersession {
	sup := newStubSupersession(domain.SupersessionExecuted)
	sup.successorOf = &sup.req
	return sup
}

func TestSuccessorCertification_NeedsAFreshGrant(t *testing.T) {
	s, sup, auth := newStubStore(), governedSuccessor(), &stubPeriodAuth{}
	rec := doRequest(successorRouter(s, sup, auth), http.MethodPost, certifyPath, nil, "certifier-2")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "period_grant_id_required") {
		t.Fatalf("without a grant: %d %s", rec.Code, rec.Body.String())
	}
	if s.certifyCalls != 0 || auth.calls != 0 {
		t.Fatalf("nothing may be consumed or certified: certify=%d consume=%d", s.certifyCalls, auth.calls)
	}
}

func TestSuccessorCertification_ConsumesScopedGrantAndPassesItToTheStore(t *testing.T) {
	s, sup, auth := newStubStore(), governedSuccessor(), &stubPeriodAuth{}
	rec := doRequest(successorRouter(s, sup, auth), http.MethodPost, certifyPath, map[string]string{"period_grant_id": "g-7"}, "certifier-2")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if auth.calls != 1 || auth.scope.GrantID != "g-7" || auth.scope.RunID != "run-1" ||
		auth.scope.RequestID != "req-1:certify" || auth.scope.RequestedBy != "requester-1" || auth.scope.ApprovedBy != "approver-1" {
		t.Fatalf("grant scope wrong: %+v calls=%d", auth.scope, auth.calls)
	}
	if !s.certifyPeriodAuthSent || s.certifyPeriodAuth.Reference != "grant-9" {
		t.Fatalf("store did not receive the authorization: %+v", s.certifyPeriodAuth)
	}
}

func TestSuccessorCertification_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		err  error
		code int
	}{
		"denied":      {domain.ErrPeriodAuthorizationDenied, http.StatusForbidden},
		"unavailable": {domain.ErrPeriodAuthorizationUnavailable, http.StatusServiceUnavailable},
		"unexpected":  {http.ErrHandlerTimeout, http.StatusServiceUnavailable},
	}
	for name, c := range cases {
		s := newStubStore()
		rec := doRequest(successorRouter(s, governedSuccessor(), &stubPeriodAuth{err: c.err}), http.MethodPost, certifyPath,
			map[string]string{"period_grant_id": "g-7"}, "certifier-2")
		if rec.Code != c.code || s.certifyCalls != 0 {
			t.Errorf("%s: got %d certify=%d", name, rec.Code, s.certifyCalls)
		}
	}
	// No authorizer configured at all: also closed.
	s := newStubStore()
	rec := doRequest(successorRouter(s, governedSuccessor(), nil), http.MethodPost, certifyPath, map[string]string{"period_grant_id": "g"}, "certifier-2")
	if rec.Code != http.StatusServiceUnavailable || s.certifyCalls != 0 {
		t.Errorf("no authorizer: %d", rec.Code)
	}
}

func TestSuccessorCertification_OrdinaryRunUntouched(t *testing.T) {
	s, sup, auth := newStubStore(), newStubSupersession(domain.SupersessionRequested), &stubPeriodAuth{}
	rec := doRequest(successorRouter(s, sup, auth), http.MethodPost, certifyPath, nil, "certifier-2")
	if rec.Code != http.StatusCreated || auth.calls != 0 || s.certifyPeriodAuthSent {
		t.Fatalf("an ordinary run needs no grant: %d consume=%d", rec.Code, auth.calls)
	}
}

func TestSuccessorCertification_StoreBackstopMapsTo400(t *testing.T) {
	s := newStubStore()
	s.certifyRunErr = domain.ErrSuccessorCertificationNeedsGrant
	rec := doRequest(successorRouter(s, newStubSupersession(domain.SupersessionRequested), &stubPeriodAuth{}), http.MethodPost, certifyPath, nil, "certifier-2")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d", rec.Code)
	}
}
