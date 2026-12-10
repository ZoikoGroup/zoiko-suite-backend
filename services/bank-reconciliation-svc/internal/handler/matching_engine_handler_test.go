package handler_test

// BR-04b handler tests: the engine route is off unless enabled, authorizes the
// same grant as matching by hand on the run's entity, never lets the engine's
// own identity prepare, and maps every outcome to a precise status. It takes no
// candidates: the only input is the run.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

type engineStub struct {
	err           error
	calls         int
	lastPreparer  string
	lastRunID     string
	lastCorrelate string
}

func (s *engineStub) RunMatchingEngine(_ context.Context, _, runID, preparer, correlationID string) (*domain.EngineRunResult, error) {
	s.calls++
	s.lastRunID, s.lastPreparer, s.lastCorrelate = runID, preparer, correlationID
	if s.err != nil {
		return nil, s.err
	}
	return &domain.EngineRunResult{RunID: runID, Matches: []domain.EngineRunMatch{}, Exceptions: []domain.EngineRunException{}}, nil
}

func engineRouter(store *stubStore, a handler.AuthZClient, eng handler.MatchingEngineStore) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(store, a, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).WithEngineIdentity("service:engine")
	if eng != nil {
		h.WithMatchingEngine(eng)
	}
	handler.RegisterRoutes(r, h)
	return r
}

const runMatchingPath = "/v1/reconciliation-runs/run-1/run-matching"

func TestEngineRoute_OffUnlessEnabled(t *testing.T) {
	r := engineRouter(newStubStore(), &stubAuthZ{}, nil)
	if rr := doRequest(r, http.MethodPost, runMatchingPath, nil, "p1"); rr.Code != http.StatusNotFound {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
}

func TestEngineRoute_RunsForTheCallerWithoutAnyCandidates(t *testing.T) {
	eng := &engineStub{}
	r := engineRouter(newStubStore(), &stubAuthZ{}, eng)
	rr := doRequest(r, http.MethodPost, runMatchingPath, nil, "p1")
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	if eng.calls != 1 || eng.lastPreparer != "p1" || eng.lastRunID != "run-1" {
		t.Fatalf("%+v", eng)
	}
}

func TestEngineRoute_RequiresAnIdempotencyKey(t *testing.T) {
	eng := &engineStub{}
	r := engineRouter(newStubStore(), &stubAuthZ{}, eng)
	req := httptest.NewRequest(http.MethodPost, runMatchingPath, nil)
	req.Header.Set("X-Tenant-Id", testTenant)
	req.Header.Set("X-Principal-Id", "p1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
}

func TestEngineRoute_AuthorizationFailsClosed(t *testing.T) {
	eng := &engineStub{}
	r := engineRouter(newStubStore(), &stubAuthZ{err: errors.New("denied")}, eng)
	if rr := doRequest(r, http.MethodPost, runMatchingPath, nil, "p1"); rr.Code == http.StatusOK || eng.calls != 0 {
		t.Fatalf("an unauthorized caller must not run the engine: %d calls=%d", rr.Code, eng.calls)
	}
}

func TestEngineRoute_EngineIdentityCannotPrepare(t *testing.T) {
	eng := &engineStub{}
	r := engineRouter(newStubStore(), &stubAuthZ{}, eng)
	rr := doRequest(r, http.MethodPost, runMatchingPath, nil, "service:engine")
	if rr.Code != http.StatusForbidden || eng.calls != 0 {
		t.Fatalf("got %d calls=%d %s", rr.Code, eng.calls, rr.Body.String())
	}
}

func TestEngineRoute_MapsOutcomes(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{domain.ErrRunNotFound, http.StatusNotFound},
		{domain.ErrRunMatchingRulesNotPinned, http.StatusNotFound},
		{domain.ErrRunPopulationNotFrozen, http.StatusConflict},
		{domain.ErrRunInvalidTransition, http.StatusConflict},
		{domain.ErrEngineMatchInvalid, http.StatusUnprocessableEntity},
		{domain.ErrEngineIdentityNotConfigured, http.StatusServiceUnavailable},
		{domain.ErrMatchingRulesIntegrity, http.StatusInternalServerError},
	}
	for _, c := range cases {
		r := engineRouter(newStubStore(), &stubAuthZ{}, &engineStub{err: c.err})
		if rr := doRequest(r, http.MethodPost, runMatchingPath, nil, "p1"); rr.Code != c.want {
			t.Errorf("%v: got %d want %d (%s)", c.err, rr.Code, c.want, rr.Body.String())
		}
	}
}
