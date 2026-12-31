package handler

import (
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

var (
	oaPathRe   = regexp.MustCompile(`^  (/\S+):\s*$`)
	oaMethodRe = regexp.MustCompile(`^    (get|post|put|patch|delete):\s*$`)
)

// openAPIOperations lists "METHOD path" for every operation in openapi.yaml (a line scan: paths sit at two spaces of
// indent, methods at four, under the top-level paths: key).
func openAPIOperations(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]bool{}
	inPaths, path := false, ""
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "paths:") {
			inPaths = true
			continue
		}
		if inPaths && line != "" && line[0] != ' ' && line[0] != '#' {
			break
		}
		if m := oaPathRe.FindStringSubmatch(line); inPaths && m != nil {
			path = m[1]
		} else if m := oaMethodRe.FindStringSubmatch(line); inPaths && m != nil && path != "" {
			ops[strings.ToUpper(m[1])+" "+path] = true
		}
	}
	return ops
}

// The S7 redrive routes and openapi.yaml list the same operations.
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
