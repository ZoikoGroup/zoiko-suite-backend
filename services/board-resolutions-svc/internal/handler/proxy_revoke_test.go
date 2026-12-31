package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/middleware"
	"zoiko.io/board-resolutions-svc/internal/store"
)

type revokeStore struct {
	store.VotingStore
	calls []string
	err   error
}

func (s *revokeStore) RevokeProxyDelegation(_ context.Context, resID, delID, actor string, req domain.RevokeProxyDelegationRequest) (*domain.ProxyDelegation, error) {
	s.calls = append(s.calls, resID+"/"+delID+"/"+actor+"/"+req.Reason)
	if s.err != nil {
		return nil, s.err
	}
	return &domain.ProxyDelegation{DelegationID: delID, ResolutionID: resID}, nil
}

func revokeRouter(t *testing.T, vs store.VotingStore, authz *stubAuthz) chi.Router {
	t.Helper()
	s := newStubStore()
	s.resolutions["r1"] = &domain.BoardResolution{ResolutionID: "r1", LegalEntityID: "le-1", Status: domain.ResolutionStatusOpen}
	s.VotingStore = vs
	h := New(s, &stubPublisher{}, authz, &stubEvidenceReq{}, zap.NewNop())
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	return r
}

func TestRevokeProxyDelegation_IsAuthorizedByItsOwnActionAndNeedsAReason(t *testing.T) {
	path := "/v1/resolutions/r1/proxy-delegations/d1/revoke"
	body := map[string]string{"reason": "holder withdrew", "evidence_ref": "notice-1"}

	// denied: refused before the store is touched, and the action checked is the dedicated one
	vs := &revokeStore{}
	az := &stubAuthz{err: errors.New("denied")}
	w := httptest.NewRecorder()
	revokeRouter(t, vs, az).ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	if w.Code == http.StatusOK || len(vs.calls) != 0 {
		t.Fatalf("a denied caller revoked a proxy: %d %v", w.Code, vs.calls)
	}
	if len(az.calls) == 0 || az.calls[len(az.calls)-1] != "RESOLUTION_PROXY_REVOKE" {
		t.Fatalf("checked %v, want RESOLUTION_PROXY_REVOKE", az.calls)
	}

	// no reason: 422 (the service's usual answer to a missing reason), store untouched
	vs = &revokeStore{}
	w = httptest.NewRecorder()
	revokeRouter(t, vs, &stubAuthz{}).ServeHTTP(w, buildRequest(http.MethodPost, path, map[string]string{"reason": " "}))
	if w.Code != http.StatusUnprocessableEntity || len(vs.calls) != 0 {
		t.Fatalf("no reason: %d %s %v", w.Code, w.Body.String(), vs.calls)
	}

	// allowed: 200, the revoker is the authenticated principal
	vs = &revokeStore{}
	w = httptest.NewRecorder()
	revokeRouter(t, vs, &stubAuthz{}).ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	if w.Code != http.StatusOK || len(vs.calls) != 1 || vs.calls[0] != "r1/d1/principal-test-01/holder withdrew" {
		t.Fatalf("revoke: %d %s %v", w.Code, w.Body.String(), vs.calls)
	}

	// already revoked: 409
	vs = &revokeStore{err: domain.ErrInvalidState.WithDetail("the delegation is already revoked")}
	w = httptest.NewRecorder()
	revokeRouter(t, vs, &stubAuthz{}).ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	if w.Code != http.StatusConflict {
		t.Fatalf("already revoked: %d %s", w.Code, w.Body.String())
	}
}
