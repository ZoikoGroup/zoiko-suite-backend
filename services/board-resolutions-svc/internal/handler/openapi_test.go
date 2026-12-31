package handler

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// TestOpenAPI_MatchesTheRouter keeps openapi.yaml honest: every route the service mounts (plus the two probes that
// cmd/server registers) is in the spec, every path+method in the spec is mounted, and every local $ref resolves.
func TestOpenAPI_MatchesTheRouter(t *testing.T) {
	raw, err := os.ReadFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("openapi.yaml does not parse: %v", err)
	}
	spec := map[string]bool{}
	for p, item := range doc["paths"].(map[string]any) {
		for m := range item.(map[string]any) {
			switch m {
			case "get", "put", "post", "patch", "delete":
				spec[strings.ToUpper(m)+" "+p] = true
			}
		}
	}

	r := chi.NewRouter()
	r.Get("/healthz", func(http.ResponseWriter, *http.Request) {}) // registered in cmd/server
	r.Get("/readyz", func(http.ResponseWriter, *http.Request) {})
	RegisterRoutes(r, New(newStubStore(), &stubPublisher{}, &stubAuthz{}, &stubEvidenceReq{}, zap.NewNop()))
	RegisterOutboxRedriveRoutes(r, NewOutboxRedriveHandler(nil, nil, nil, DefaultRedriveConfig()))
	routes := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for k := range routes {
		if !spec[k] && k != "GET /healthz" && k != "GET /readyz" {
			t.Errorf("router route missing from the spec: %s", k)
		}
	}
	for k := range spec {
		if !routes[k] && k != "GET /healthz" && k != "GET /readyz" {
			t.Errorf("spec operation not in the router: %s", k)
		}
	}

	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				if s, ok := c.(string); ok && k == "$ref" && strings.HasPrefix(s, "#/") {
					var cur any = doc
					for _, part := range strings.Split(strings.TrimPrefix(s, "#/"), "/") {
						m, ok := cur.(map[string]any)
						if !ok {
							t.Errorf("unresolved $ref %s", s)
							return
						}
						if cur, ok = m[part]; !ok {
							t.Errorf("unresolved $ref %s", s)
							return
						}
					}
				}
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(doc)
}
