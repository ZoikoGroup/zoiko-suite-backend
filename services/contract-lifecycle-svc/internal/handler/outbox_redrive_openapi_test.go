package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// The Q16 redrive routes and openapi.yaml list the same operations.
func TestOutboxRedriveRoutesMatchOpenAPI(t *testing.T) {
	r := chi.NewRouter()
	RegisterOutboxRedriveRoutes(r, NewOutboxRedriveHandler(nil, nil, nil, DefaultRedriveConfig()))
	routes := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(routes) != 7 {
		t.Fatalf("expected 7 redrive routes, got %d: %v", len(routes), routes)
	}
	ops := openAPIOperations(t)
	for route := range routes {
		if !ops[route] {
			t.Errorf("%s is registered but not in openapi.yaml", route)
		}
	}
	for op := range ops {
		if strings.Contains(op, "/v1/admin/outbox") && !routes[op] {
			t.Errorf("%s is in openapi.yaml but not registered", op)
		}
	}
}
