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
func TestAFinalStateConflictCarriesItsSection4Type(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/bnk07/payments/p1/confirm-settlement", nil)
	req.Header.Set("X-Request-Id", "req-00000001")
	req.Header.Set("X-Correlation-ID", "corr-1")
	rr := httptest.NewRecorder()
	apicontract.RequestID(apicontract.CaptureRequest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		WriteFor(w, http.StatusConflict, "final_state_conflict", "final")
	}))).ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict || rr.Header().Get("Content-Type") != "application/problem+json" ||
		rr.Header().Get("X-Request-Id") != "req-00000001" {
		t.Fatalf("%d %v", rr.Code, rr.Header())
	}
	want := map[string]any{
		"type": banking.ProblemFinalStateConflict.URI(), "title": banking.ProblemFinalStateConflict.Title(),
		"status": float64(409), "detail": "final", "code": "final_state_conflict",
		"error": "final_state_conflict", "request_id": "req-00000001", "correlation_id": "corr-1",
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
	Write(rr, nil, http.StatusServiceUnavailable, "authorization_unavailable", "", map[string]any{"error": "x", "hint": "h"})
	body := decode(t, rr)
	if body["type"] != "https://api.zoikosuite.com/problems/authorization-unavailable" || body["title"] != "Service Unavailable" ||
		body["error"] != "authorization_unavailable" || body["retryable"] != true || body["hint"] != "h" {
		t.Fatalf("%v", body)
	}
	for _, k := range []string{"request_id", "instance", "detail"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s without a request or detail: %v", k, body)
		}
	}
}

// Without CaptureRequest there is no request to read: still a full problem.
func TestWriteForWithoutACapturedRequest(t *testing.T) {
	rr := httptest.NewRecorder()
	WriteFor(rr, http.StatusNotFound, "payment_not_found", "payment execution state not found")
	body := decode(t, rr)
	if body["code"] != "payment_not_found" || body["detail"] != "payment execution state not found" || body["status"] != float64(404) {
		t.Fatalf("%v", body)
	}
	if _, ok := body["request_id"]; ok {
		t.Fatalf("no request, no request id: %v", body)
	}
}

func TestUnknownRoutesAndMethodsAreProblems(t *testing.T) {
	r := chi.NewRouter()
	r.NotFound(NotFound)
	r.MethodNotAllowed(MethodNotAllowed)
	r.Get("/bnk07/payments", func(http.ResponseWriter, *http.Request) {})
	for _, c := range []struct {
		method, path, code string
		status             int
	}{
		{http.MethodGet, "/v1/nowhere", "route_not_found", http.StatusNotFound},
		{http.MethodDelete, "/bnk07/payments", "method_not_allowed", http.StatusMethodNotAllowed},
	} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(c.method, c.path, nil))
		if body := decode(t, rr); rr.Code != c.status || body["code"] != c.code || body["error"] != c.code {
			t.Errorf("%s %s: %d %v", c.method, c.path, rr.Code, body)
		}
	}
}

func TestCodeAndDetail(t *testing.T) {
	for _, c := range []struct {
		status            int
		msg, code, detail string
	}{
		{400, "missing_tenant_scope", "missing_tenant_scope", ""},
		{503, "store_unavailable", "store_unavailable", ""},
		{400, "legal_entity_id is required", "invalid_request", "legal_entity_id is required"},
		{500, "failed to list statements", "internal_error", "failed to list statements"},
		{503, "store unavailable", "service_unavailable", "store unavailable"},
		{503, "currency_registry_unavailable: cannot verify", "service_unavailable", "currency_registry_unavailable: cannot verify"},
		{422, "Bad_Code", "unprocessable", "Bad_Code"},
		{400, "trailing_", "invalid_request", "trailing_"},
		{400, "", "invalid_request", ""},
		{409, "two__underscores", "conflict", "two__underscores"},
	} {
		if code, detail := CodeAndDetail(c.status, c.msg); code != c.code || detail != c.detail {
			t.Errorf("%d %q -> %q %q, want %q %q", c.status, c.msg, code, detail, c.code, c.detail)
		}
	}
}

// The mapping is exactly B16's.
func TestTheMappingIsB16s(t *testing.T) {
	want := map[string]banking.ProblemType{
		"outside_replay_window": banking.ProblemCallbackReplayed,
		"final_state_conflict":  banking.ProblemFinalStateConflict,
		"open_status_conflict":  banking.ProblemFinalStateConflict,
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
	got["invalid_transition"] = banking.ProblemFinalStateConflict
	// A duplicate callback is not a refusal (200 "duplicate"), and a lifecycle step
	// the payment does not allow is not a final-state conflict.
	if TypeFor("invalid_transition") != "" || TypeFor("duplicate") != "" || TypeFor("signature_invalid") != "" || TypeFor("no_open_conflict") != "" {
		t.Fatal("only listed codes carry a type")
	}
}

// Every mapped code is written by a handler, every code a handler names is
// lower_snake_case (ZS-API-001 §12), and no handler writes a body of its own.
func TestCodesAgainstTheHandlers(t *testing.T) {
	files, _ := filepath.Glob("../handler/*.go")
	// The profile-driven provider callback refusals (outside_replay_window, ...)
	// are named by the callbacks processor; ProviderCallback writes them.
	cb, _ := filepath.Glob("../callbacks/*.go")
	files = append(files, cb...)
	coded := regexp.MustCompile(`writeErrorCode\(w, http\.Status\w+, "([^"]*)"`)
	legacy := regexp.MustCompile(`writeError\(w, http\.Status\w+, "([^"]*)"\)`)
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
		for _, m := range coded.FindAllStringSubmatch(string(b), -1) {
			n++
			if !IsCode(m[1]) {
				t.Errorf("%s writes code %q", filepath.Base(f), m[1])
			}
		}
		for _, m := range legacy.FindAllStringSubmatch(string(b), -1) {
			n++
			if strings.Contains(m[1], "not found") || strings.Contains(m[1], "final") || strings.Contains(m[1], "conflict") || strings.Contains(m[1], "replay") {
				t.Errorf("%s: %q deserves its own code", filepath.Base(f), m[1])
			}
		}
	}
	if n < 70 {
		t.Fatalf("found only %d refusals; the patterns no longer match the handlers", n)
	}
	for c := range Codes() {
		if !strings.Contains(src.String(), `"`+c+`"`) {
			t.Errorf("%s is mapped but no handler writes it", c)
		}
	}
	if strings.Contains(src.String(), `map[string]string{"error"`) {
		t.Error("a handler writes its own error body")
	}
}
