package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

// The phase 2 routes (reference checks, archive readiness) are registered and documented in openapi.yaml, and the
// documented operations are registered.
func TestPhase2RoutesMatchOpenAPI(t *testing.T) {
	h := New(newStubStore(), &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).WithLifecycleExt(&fakeExt{})
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	base := NewMatterHandler(h, nil, nil)
	RegisterMatterRoutes(r, base)
	RegisterMatterStateRoutes(r, NewMatterStateHandler(base, nil))

	routes := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ops := openAPIOperations(t)
	for _, op := range []string{
		"GET /v1/contracts/{id}/reference-checks",
		"GET /v1/contracts/{id}/clauses",
		"POST /v1/contracts/{id}/clauses",
		"POST /v1/contracts/{id}/clauses/{link_id}/remove",
		"GET /v1/contracts/{id}/execution-readiness",
		"GET /v1/legal-matters/{id}/archive-readiness",
		"POST /v1/legal-matters/{id}/archive",
	} {
		if !routes[op] {
			t.Errorf("%s is not registered", op)
		}
		if !ops[op] {
			t.Errorf("%s is not in openapi.yaml", op)
		}
	}
}
