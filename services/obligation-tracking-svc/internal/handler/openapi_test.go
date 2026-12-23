package handler

import (
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"zoiko.io/obligation-tracking-svc/internal/store"
)

// TestOpenAPI_MatchesRouter keeps openapi.yaml honest: every path+method in the spec must be a registered route and
// every registered route (plus the two probes main registers) must be in the spec.
func TestOpenAPI_MatchesRouter(t *testing.T) {
	raw, err := os.ReadFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("openapi.yaml does not parse: %v", err)
	}
	inSpec := map[string]bool{}
	for p, item := range spec.Paths {
		for m := range item {
			switch m {
			case "get", "put", "post", "patch", "delete":
				inSpec[strings.ToUpper(m)+" "+p] = true
			}
		}
	}

	// the extension routes register only with an ExtStore; the value is never called here
	h := New(newStubStore(), &stubAuthzClient{}, nil).WithExt((*store.PgStore)(nil)).WithDisputes((*store.PgStore)(nil)).WithContainment(nil)
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	RegisterOutboxRedriveRoutes(r, NewOutboxRedriveHandler(nil, nil, nil, DefaultRedriveConfig()))
	r.Get("/healthz", func(http.ResponseWriter, *http.Request) {}) // registered by cmd/server
	r.Get("/readyz", func(http.ResponseWriter, *http.Request) {})
	inRouter := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		inRouter[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(inRouter) == 0 {
		t.Fatal("no routes found")
	}
	var missing, extra []string
	for k := range inRouter {
		if !inSpec[k] {
			missing = append(missing, k)
		}
	}
	for k := range inSpec {
		if !inRouter[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("router routes missing from openapi.yaml: %v; spec operations not in the router: %v", missing, extra)
	}
	t.Logf("router routes = %d, spec operations = %d", len(inRouter), len(inSpec))
}
