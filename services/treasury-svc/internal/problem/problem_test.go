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
	"github.com/go-chi/chi/v5/middleware"
	"zoiko.io/contract/banking"
)

func decode(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, rr.Body.String())
	}
	return body
}

func request() *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/treasury/transfers/t1/execute", nil)
	r.Header.Set("X-Request-Id", "req-1")
	r.Header.Set("X-Correlation-ID", "corr-1")
	return r
}

// A refusal that is a §4 condition: the Banking type, its fixed title, every
// ZS-API-001 §12 member, the legacy "error" member, and nothing else.
func TestABankingConditionCarriesItsSection4Type(t *testing.T) {
	rr := httptest.NewRecorder()
	var served *http.Request
	middleware.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = r
		Write(w, r, http.StatusPreconditionFailed, "cash_source_stale", "the latest balance is old", nil)
	})).ServeHTTP(rr, request())

	if rr.Code != http.StatusPreconditionFailed {
		t.Fatalf("status %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type %q", ct)
	}
	if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control %q", cc)
	}
	want := map[string]any{
		"type":           "https://api.zoikosuite.com/problems/cash-source-stale",
		"title":          banking.ProblemCashSourceStale.Title(),
		"status":         float64(412),
		"detail":         "the latest balance is old",
		"code":           "cash_source_stale",
		"error":          "cash_source_stale",
		"request_id":     middleware.GetReqID(served.Context()),
		"correlation_id": "corr-1",
		"instance":       "urn:zoikosuite:problem:" + middleware.GetReqID(served.Context()),
		"retryable":      false,
	}
	body := decode(t, rr)
	if body["request_id"] != "req-1" {
		t.Errorf("request_id %v, want the caller's X-Request-Id", body["request_id"])
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
	if len(body) != len(want) {
		t.Errorf("members %v, want exactly %d", body, len(want))
	}
	if rr.Header().Get("Zoiko-Request-Id") != "req-1" {
		t.Errorf("Zoiko-Request-Id %q", rr.Header().Get("Zoiko-Request-Id"))
	}
}

// Any other code keeps its own type URI and the status text as title; a
// generated request id (no X-Request-Id sent) is the one chi logs.
func TestAnyOtherCodeKeepsItsOwnType(t *testing.T) {
	rr := httptest.NewRecorder()
	var served *http.Request
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	middleware.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = r
		Write(w, r, http.StatusNotFound, "transfer_not_found", "", nil)
	})).ServeHTTP(rr, r)
	body := decode(t, rr)
	if body["type"] != "https://api.zoikosuite.com/problems/transfer-not-found" || body["title"] != "Not Found" ||
		body["code"] != "transfer_not_found" || body["error"] != "transfer_not_found" {
		t.Fatalf("body %v", body)
	}
	if id := middleware.GetReqID(served.Context()); id == "" || body["request_id"] != id {
		t.Fatalf("request_id %v, chi's id %q", body["request_id"], id)
	}
	if _, ok := body["detail"]; ok {
		t.Error("an empty detail is omitted")
	}
}

func TestOutagesAreRetryableAndRefusalsAreNot(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusServiceUnavailable: true, http.StatusTooManyRequests: true, http.StatusGatewayTimeout: true,
		http.StatusConflict: false, http.StatusBadRequest: false, http.StatusInternalServerError: false,
	} {
		rr := httptest.NewRecorder()
		Write(rr, nil, status, "c", "", nil)
		if got := decode(t, rr)["retryable"]; got != want {
			t.Errorf("%d: retryable %v, want %v", status, got, want)
		}
	}
}

// Extra members are added; none replaces a §12 member or the legacy error.
func TestExtraMembersNeverReplaceTheContract(t *testing.T) {
	rr := httptest.NewRecorder()
	Write(rr, request(), http.StatusForbidden, "step_up_required", "d", map[string]any{
		"reason_codes": []string{"AUTHN_AGE"}, "error": "other", "code": "other", "status": 200, "type": "x",
	})
	body := decode(t, rr)
	if body["error"] != "step_up_required" || body["code"] != "step_up_required" || body["status"] != float64(403) ||
		body["type"] != "https://api.zoikosuite.com/problems/step-up-required" {
		t.Fatalf("body %v", body)
	}
	if rc, _ := body["reason_codes"].([]any); len(rc) != 1 || rc[0] != "AUTHN_AGE" {
		t.Fatalf("reason_codes %v", body["reason_codes"])
	}
}

// Without a request there is nothing to identify it by; the document is
// still complete otherwise.
func TestWithoutARequest(t *testing.T) {
	rr := httptest.NewRecorder()
	WriteFor(rr, http.StatusConflict, "leg_evidence_conflict", "d")
	body := decode(t, rr)
	for _, k := range []string{"request_id", "correlation_id", "instance"} {
		if _, ok := body[k]; ok {
			t.Errorf("%s present without a request: %v", k, body)
		}
	}
	if body["type"] != banking.ProblemFinalStateConflict.URI() || body["code"] != "leg_evidence_conflict" {
		t.Fatalf("body %v", body)
	}
}

// Capture's request is found through writers that wrap it (chi's own, here),
// and handlers that only see w still name the request.
func TestCaptureReachesHandlersThroughWrappers(t *testing.T) {
	rr := httptest.NewRecorder()
	h := Capture(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		if RequestOf(ww) == nil {
			t.Error("request not found through a wrapper")
		}
		WriteFor(ww, http.StatusConflict, "protected_fields_changed", "")
	}))
	h.ServeHTTP(rr, request())
	body := decode(t, rr)
	if body["request_id"] != "req-1" || body["correlation_id"] != "corr-1" ||
		body["type"] != banking.ProblemTreasuryAuthInvalidated.URI() {
		t.Fatalf("body %v", body)
	}
	if RequestOf(httptest.NewRecorder()) != nil || RequestOf(nil) != nil {
		t.Fatal("a writer Capture never saw has no request")
	}
}

type loopWriter struct{ http.ResponseWriter }

func (l loopWriter) Unwrap() http.ResponseWriter { return l }

func TestRequestOfStopsOnAWriterThatUnwrapsToItself(t *testing.T) {
	if RequestOf(loopWriter{httptest.NewRecorder()}) != nil {
		t.Fatal("want nil")
	}
}

func TestUnknownRoutesAndMethodsAreProblems(t *testing.T) {
	r := chi.NewRouter()
	r.Use(Capture)
	r.NotFound(NotFound)
	r.MethodNotAllowed(MethodNotAllowed)
	r.Get("/v1/treasury/transfers", func(w http.ResponseWriter, _ *http.Request) {})
	for _, c := range []struct {
		method, path string
		status       int
		code         string
	}{
		{http.MethodGet, "/v1/nowhere", http.StatusNotFound, "route_not_found"},
		{http.MethodDelete, "/v1/treasury/transfers", http.StatusMethodNotAllowed, "method_not_allowed"},
	} {
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, httptest.NewRequest(c.method, c.path, nil))
		body := decode(t, rr)
		if rr.Code != c.status || body["code"] != c.code || rr.Header().Get("Content-Type") != "application/problem+json" {
			t.Errorf("%s %s: %d %v", c.method, c.path, rr.Code, body)
		}
	}
}

// Every mapping names a §4 type, and every mapped code is one treasury
// actually writes, so a renamed code cannot silently lose its type.
func TestEveryMappedCodeIsWrittenByTreasury(t *testing.T) {
	files, _ := filepath.Glob("../handler/*.go")
	var src strings.Builder
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
	}
	code := src.String()
	snake := regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	for c, pt := range Codes() {
		if !pt.Known() {
			t.Errorf("%s maps to %q, not a §4 type", c, pt)
		}
		if !snake.MatchString(c) {
			t.Errorf("%s is not lower_snake_case", c)
		}
		written := strings.Contains(code, `"`+c+`"`)
		if role, rest, ok := strings.Cut(c, "_"); ok && (role == "source" || role == "target") {
			written = written || strings.Contains(code, `role+"_`+rest+`"`)
		}
		if !written {
			t.Errorf("%s is mapped but no handler writes it", c)
		}
		if TypeFor(c) != pt {
			t.Errorf("TypeFor(%s) = %s", c, TypeFor(c))
		}
	}
	if TypeFor("") != "" || TypeFor("source_account_not_active") != "" || TypeFor("Cash_Source_Stale") != "" {
		t.Fatal("only listed codes carry a type")
	}
	// Codes is a copy: changing it changes nothing.
	m := Codes()
	m["transfer_not_found"] = banking.ProblemFinalStateConflict
	if TypeFor("transfer_not_found") != "" {
		t.Fatal("Codes leaked the map")
	}
}

// The mapping is exactly the one B52 records; a change to it is a contract
// change and has to change this table and B52 together.
func TestTheMappingIsB52s(t *testing.T) {
	want := map[string]banking.ProblemType{
		"source_account_unverified": banking.ProblemBankAccountUnverified,
		"target_account_unverified": banking.ProblemBankAccountUnverified,
		"cash_source_stale":         banking.ProblemCashSourceStale,
		"protected_fields_changed":  banking.ProblemTreasuryAuthInvalidated,
		"transfer_type_revoked":     banking.ProblemTreasuryAuthInvalidated,
		"fee_policy_not_active":     banking.ProblemTreasuryAuthInvalidated,
		"prior_payment_unresolved":  banking.ProblemPaymentOutcomeUnknown,
		"leg_evidence_conflict":     banking.ProblemFinalStateConflict,
	}
	got := Codes()
	if len(got) != len(want) {
		t.Fatalf("%d mappings, want %d: %v", len(got), len(want), got)
	}
	for c, pt := range want {
		if got[c] != pt {
			t.Errorf("%s -> %q, want %q", c, got[c], pt)
		}
	}
}

// Every code treasury writes is lower_snake_case (ZS-API-001 §12).
func TestEveryWrittenCodeIsLowerSnakeCase(t *testing.T) {
	files, _ := filepath.Glob("../handler/*.go")
	call := regexp.MustCompile(`(?:writeError|problem\.Write)\(w, (?:r, )?http\.Status\w+, "([^"]+)"`)
	snake := regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, m := range call.FindAllStringSubmatch(string(b), -1) {
			n++
			if !snake.MatchString(m[1]) {
				t.Errorf("%s writes %q", filepath.Base(f), m[1])
			}
		}
	}
	if n < 200 {
		t.Fatalf("found only %d refusals; the pattern no longer matches the handlers", n)
	}
}
