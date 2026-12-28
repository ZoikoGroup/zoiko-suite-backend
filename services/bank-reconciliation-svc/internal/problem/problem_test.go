package problem

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"zoiko.io/contract/banking"
	"zoiko.io/identity-envelope/apicontract"
)

func decode(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %v: %s", err, rr.Body.String())
	}
	return body
}

// A §4 condition: the Banking type and title, every §12 member, the legacy
// "error" member and nothing else; the request id is the one the router gave.
func TestAnUnresolvedReconciliationCarriesItsSection4Type(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/reconciliation-runs/r1/certify", nil)
	req.Header.Set("X-Request-Id", "req-00000001")
	req.Header.Set("X-Correlation-ID", "corr-1")
	rr := httptest.NewRecorder()
	apicontract.RequestID(apicontract.CaptureRequest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteFor(w, http.StatusUnprocessableEntity, "reconciling_items_pending", "approve or reject them first")
	}))).ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity || rr.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("%d %v", rr.Code, rr.Header())
	}
	want := map[string]any{
		"type": banking.ProblemReconciliationUnresolved.URI(), "title": banking.ProblemReconciliationUnresolved.Title(),
		"status": float64(422), "detail": "approve or reject them first", "code": "reconciling_items_pending",
		"error": "reconciling_items_pending", "request_id": "req-00000001", "correlation_id": "corr-1",
		"instance": "urn:zoikosuite:problem:req-00000001", "retryable": false,
	}
	body := decode(t, rr)
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
	if len(body) != len(want) {
		t.Errorf("members %v", body)
	}
}

func TestAnyOtherCodeKeepsItsOwnTypeAndOutagesAreRetryable(t *testing.T) {
	rr := httptest.NewRecorder()
	Write(rr, nil, http.StatusServiceUnavailable, "store_unavailable", "", map[string]any{"error": "x", "hint": "h"})
	body := decode(t, rr)
	if body["type"] != "https://api.zoikosuite.com/problems/store-unavailable" || body["title"] != "Service Unavailable" ||
		body["error"] != "store_unavailable" || body["retryable"] != true || body["hint"] != "h" {
		t.Fatalf("%v", body)
	}
	for _, k := range []string{"request_id", "instance", "detail"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s without a request or detail: %v", k, body)
		}
	}
}

func TestUnknownRoutesAndMethodsAreProblems(t *testing.T) {
	r := chi.NewRouter()
	r.NotFound(NotFound)
	r.MethodNotAllowed(MethodNotAllowed)
	r.Get("/v1/reconciliation-runs", func(http.ResponseWriter, *http.Request) {})
	for _, c := range []struct {
		method, path, code string
		status             int
	}{
		{http.MethodGet, "/v1/nowhere", "route_not_found", http.StatusNotFound},
		{http.MethodDelete, "/v1/reconciliation-runs", "method_not_allowed", http.StatusMethodNotAllowed},
	} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(c.method, c.path, nil))
		if body := decode(t, rr); rr.Code != c.status || body["code"] != c.code {
			t.Errorf("%s %s: %d %v", c.method, c.path, rr.Code, body)
		}
	}
}

// The mapping is exactly B68's.
func TestTheMappingIsB68s(t *testing.T) {
	want := map[string]banking.ProblemType{
		"reconciling_items_pending":      banking.ProblemReconciliationUnresolved,
		"material_residual_blocked":      banking.ProblemReconciliationUnresolved,
		"balance_unexplained_difference": banking.ProblemReconciliationUnresolved,
	}
	got := Codes()
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for c, pt := range want {
		if got[c] != pt || TypeFor(c) != pt || !pt.Known() {
			t.Errorf("%s -> %q", c, got[c])
		}
	}
	got["run_not_found"] = banking.ProblemFinalStateConflict
	if TypeFor("run_not_found") != "" || TypeFor("balance_not_proven") != "" {
		t.Fatal("only listed codes carry a type")
	}
}

// Every mapped code is written by a handler, and every written code is
// lower_snake_case (ZS-API-001 §12).
func TestCodesAgainstTheHandlers(t *testing.T) {
	files, _ := filepath.Glob("../handler/*.go")
	call := regexp.MustCompile(`writeError\(w, http\.Status\w+, "([^"]+)"`)
	snake := regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	var src strings.Builder
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
		for _, m := range call.FindAllStringSubmatch(string(b), -1) {
			n++
			if !snake.MatchString(m[1]) {
				t.Errorf("%s writes %q", filepath.Base(f), m[1])
			}
		}
	}
	if n < 250 {
		t.Fatalf("found only %d refusals; the pattern no longer matches the handlers", n)
	}
	for c := range Codes() {
		if !strings.Contains(src.String(), `"`+c+`"`) {
			t.Errorf("%s is mapped but no handler writes it", c)
		}
	}
}
