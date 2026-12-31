package handler

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// TestOpenAPI_MatchesTheRouter keeps openapi.yaml honest: every route the service mounts (plus the two probes that
// cmd/server registers) is in the spec, every path+method in the spec is mounted, and every $ref resolves.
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

	logger := zap.NewNop()
	h := New(nil, nil, logger).WithLibraryExt(&stubExt{})
	r := chi.NewRouter()
	r.Get("/healthz", func(http.ResponseWriter, *http.Request) {}) // registered in cmd/server
	r.Get("/readyz", func(http.ResponseWriter, *http.Request) {})
	RegisterRoutes(r, h)
	RegisterLibraryExtRoutes(r, h)
	RegisterOutboxRedriveRoutes(r, NewOutboxRedriveHandler(nil, nil, nil, DefaultRedriveConfig()))
	routes := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var problems []string
	for k := range routes {
		if !spec[k] {
			problems = append(problems, "router route missing from the spec: "+k)
		}
	}
	for k := range spec {
		if !routes[k] {
			problems = append(problems, "spec operation not in the router: "+k)
		}
	}

	var refs []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				if s, ok := c.(string); ok && k == "$ref" {
					refs = append(refs, s)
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
	for _, ref := range refs {
		var cur any = doc
		for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			m, ok := cur.(map[string]any)
			if !ok || m[part] == nil {
				problems = append(problems, "unresolved $ref "+ref)
				break
			}
			cur = m[part]
		}
	}
	sort.Strings(problems)
	if len(problems) > 0 {
		t.Fatal(strings.Join(problems, "\n"))
	}
	t.Log(fmt.Sprintf("%d router routes, %d spec operations, %d refs", len(routes), len(spec), len(refs)))
}
