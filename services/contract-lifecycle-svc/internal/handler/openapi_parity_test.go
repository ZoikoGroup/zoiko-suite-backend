package handler

import (
	"net/http"
	"os"
	"regexp"
	"sort"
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

// The IP register routes and openapi.yaml must list the same operations.
func TestIPRoutesMatchOpenAPI(t *testing.T) {
	h := &Handler{}
	p := NewIPHandler(h, nil)
	r := chi.NewRouter()
	RegisterIPRoutes(r, p)
	RegisterIPLeadRoutes(r, NewIPLeadHandler(h, nil))
	RegisterIPFeeRoutes(r, NewIPFeeHandler(p, nil))
	RegisterIPModelRoutes(r, NewIPModelHandler(p, nil))
	RegisterIPBackfillRoutes(r, NewIPBackfillHandler(p, nil))
	RegisterIPReviewRoutes(r, NewIPReviewHandler(p, nil, nil))

	routes := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		if route == "" {
			return nil
		}
		routes[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ops := openAPIOperations(t)

	var missingDoc, missingRoute []string
	for k := range routes {
		if !ops[k] {
			missingDoc = append(missingDoc, k)
		}
	}
	for k := range ops {
		if strings.Contains(k, " /v1/ip-") && !routes[k] {
			missingRoute = append(missingRoute, k)
		}
	}
	sort.Strings(missingDoc)
	sort.Strings(missingRoute)
	if len(missingDoc) > 0 {
		t.Errorf("routes with no openapi.yaml operation: %v", missingDoc)
	}
	if len(missingRoute) > 0 {
		t.Errorf("openapi.yaml IP operations with no route: %v", missingRoute)
	}
}
