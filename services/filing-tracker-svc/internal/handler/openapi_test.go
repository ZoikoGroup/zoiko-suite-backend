package handler

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// TestOpenAPIMatchesRouter keeps openapi.yaml and the router in step: every route the router serves is in the spec,
// every operation in the spec is served, and every operation names the permission it checks.
func TestOpenAPIMatchesRouter(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]interface{} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("openapi.yaml does not parse: %v", err)
	}
	spec := map[string]bool{}
	for p, ops := range doc.Paths {
		for m, op := range ops {
			if m == "parameters" {
				continue
			}
			opm, _ := op.(map[string]interface{})
			spec[strings.ToUpper(m)+" "+p] = true
			if p != "/healthz" && p != "/readyz" {
				if a, _ := opm["x-required-action"].(string); a == "" {
					t.Errorf("%s %s has no x-required-action", strings.ToUpper(m), p)
				}
			}
		}
	}

	log := zap.NewNop()
	h := New(newMockStore(), &recordingAuthz{}, log)
	r := chi.NewRouter()
	r.Get("/healthz", func(http.ResponseWriter, *http.Request) {})
	r.Get("/readyz", func(http.ResponseWriter, *http.Request) {})
	RegisterRoutes(r, h)
	RegisterPermitRoutes(r, NewPermitHandler(h, &fakePermitStore{}))
	RegisterLeadRoutes(r, NewLeadHandler(h, nil))
	RegisterOutboxRedriveRoutes(r, NewOutboxRedriveHandler(nil, nil, nil, DefaultRedriveConfig()))
	routes := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		if route == "" {
			route = "/"
		}
		routes[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var missing, extra []string
	for k := range routes {
		if !spec[k] {
			missing = append(missing, k)
		}
	}
	for k := range spec {
		if !routes[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("router routes missing from the spec: %v; spec operations the router does not serve: %v", missing, extra)
	}
	t.Logf("%d operations on %d paths match the router", len(spec), len(doc.Paths))
}
