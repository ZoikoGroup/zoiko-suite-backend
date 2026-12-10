package handler_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
)

// deciderAuthz is an authorization client that can also return the PDP decision (authz.Decider).
type deciderAuthz struct {
	stubAuthZ
	dec domain.AuthorityDecision
	err error
}

func (d *deciderAuthz) Decide(_ context.Context, _, _, _ string) (domain.AuthorityDecision, error) {
	return d.dec, d.err
}

func deciderRouter(s *stubStore, a *deciderAuthz) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, a, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).WithBookSource(&stubBook{}).WithAccountRegistry(&stubRegistry{})
	handler.RegisterRoutes(r, h)
	return r
}

func TestCertifyRun_PassesPDPDecisionToStore(t *testing.T) {
	s := newStubStore()
	a := &deciderAuthz{dec: domain.AuthorityDecision{DecisionID: "dec-9", PolicySetVersion: "ps-1"}}
	rec := doRequest(deciderRouter(s, a), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if !s.certifyDecisionSent || s.certifyDecision.DecisionID != "dec-9" {
		t.Fatalf("store did not receive the decision: %+v sent=%v", s.certifyDecision, s.certifyDecisionSent)
	}
}

func TestCertifyRun_UnmetObligationRefusedBeforeStore(t *testing.T) {
	s := newStubStore()
	a := &deciderAuthz{dec: domain.AuthorityDecision{DecisionID: "d", Obligations: []string{"SOMETHING_NEW"}}}
	rec := doRequest(deciderRouter(s, a), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "principal-1")
	if rec.Code != http.StatusForbidden || s.certifyCalls != 0 {
		t.Fatalf("expected 403 and no store call, got %d calls=%d: %s", rec.Code, s.certifyCalls, rec.Body.String())
	}
}

func TestCertifyRun_DecisionFailuresFailClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code int
	}{
		"denied":      {domain.ErrAuthorizationDenied, http.StatusForbidden},
		"unavailable": {domain.ErrAuthorizationServiceUnavailable, http.StatusServiceUnavailable},
	} {
		s := newStubStore()
		rec := doRequest(deciderRouter(s, &deciderAuthz{err: tc.err}), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "principal-1")
		if rec.Code != tc.code || s.certifyCalls != 0 {
			t.Errorf("%s: got %d calls=%d", name, rec.Code, s.certifyCalls)
		}
	}
}

func TestCertifyRun_StoreRefusesExpiredDecision_Returns403(t *testing.T) {
	s := newStubStore()
	s.certifyRunErr = domain.ErrAuthorityDecisionExpired
	rec := doRequest(deciderRouter(s, &deciderAuthz{dec: domain.AuthorityDecision{DecisionID: "d"}}), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "principal-1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
}
