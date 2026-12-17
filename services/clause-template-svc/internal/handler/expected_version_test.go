package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/clause-template-svc/internal/domain"
	"zoiko.io/clause-template-svc/internal/store"
)

// probe reports what the store would see in its context, and that the body is still readable.
func probe(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v, ok := store.ExpectedVersionFrom(r.Context())
		b := make([]byte, 64)
		n, _ := r.Body.Read(b)
		w.Header().Set("X-Seen", map[bool]string{true: "yes", false: "no"}[ok])
		w.Header().Set("X-Seen-Version", itoa(v))
		w.Header().Set("X-Body", string(b[:n]))
		w.WriteHeader(http.StatusNoContent)
	})
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	s := ""
	for ; v > 0; v /= 10 {
		s = string(rune('0'+v%10)) + s
	}
	return s
}

func do(t *testing.T, header, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/clauses/c1/approve", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if header != "" {
		req.Header.Set("X-Expected-Version", header)
	}
	w := httptest.NewRecorder()
	expectedVersion(probe(t)).ServeHTTP(w, req)
	return w
}

func TestExpectedVersion_AbsentLeavesTheRequestAlone(t *testing.T) {
	for _, body := range []string{"", `{"title":"x"}`, `{"expected_version":null}`, `not json`} {
		w := do(t, "", body)
		if w.Code != http.StatusNoContent || w.Header().Get("X-Seen") != "no" {
			t.Fatalf("body %q: code %d seen %s", body, w.Code, w.Header().Get("X-Seen"))
		}
		if got := w.Header().Get("X-Body"); got != body {
			t.Fatalf("body not restored: %q != %q", got, body)
		}
	}
}

func TestExpectedVersion_FromHeaderOrBody(t *testing.T) {
	w := do(t, "3", "")
	if w.Code != http.StatusNoContent || w.Header().Get("X-Seen-Version") != "3" {
		t.Fatalf("header: %d %v", w.Code, w.Header())
	}
	w = do(t, "", `{"expected_version": 7, "note":"n"}`)
	if w.Code != http.StatusNoContent || w.Header().Get("X-Seen-Version") != "7" {
		t.Fatalf("body: %d %v", w.Code, w.Header())
	}
	if !strings.Contains(w.Header().Get("X-Body"), `"note"`) {
		t.Fatalf("handler no longer sees the body: %q", w.Header().Get("X-Body"))
	}
	if w = do(t, "4", `{"expected_version":4}`); w.Header().Get("X-Seen-Version") != "4" {
		t.Fatalf("agreeing header and body: %v", w.Header())
	}
}

func TestExpectedVersion_MalformedIs400(t *testing.T) {
	cases := []struct{ header, body string }{
		{"0", ""}, {"-1", ""}, {"abc", ""}, {"1.5", ""},
		{"", `{"expected_version":0}`}, {"", `{"expected_version":-2}`}, {"", `{"expected_version":"3"}`},
		{"", `{"expected_version":1.5}`}, {"", `{"expected_version":true}`},
		{"2", `{"expected_version":3}`},
	}
	for _, c := range cases {
		w := do(t, c.header, c.body)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_expected_version") {
			t.Fatalf("header %q body %q: %d %s", c.header, c.body, w.Code, w.Body.String())
		}
	}
}

func TestVersionConflict_Is409WithTheCurrentRowVersion(t *testing.T) {
	logger, _ := zap.NewDevelopment()
	h := New(nil, nil, logger)
	w := httptest.NewRecorder()
	h.writeLifecycleErr(w, "x", &domain.VersionConflict{Expected: 2, Current: 5})
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d", w.Code)
	}
	for _, want := range []string{`"code":"version_conflict"`, `"row_version":5`, `"expected_version":2`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s missing from %s", want, w.Body.String())
		}
	}
	w = httptest.NewRecorder()
	if !writeExtErr(w, &domain.VersionConflict{Expected: 1, Current: 2}) || w.Code != http.StatusConflict {
		t.Fatalf("ext path: %d", w.Code)
	}
}

func TestExpectedVersion_RoutesAreWired(t *testing.T) {
	// The middleware is on the state-changing routes: a malformed value is refused before the handler runs.
	st := seededStub()
	r := extRouter(st, &stubExt{}, &stubAuthz{})
	for _, p := range []struct{ method, path string }{
		{http.MethodPut, "/v1/clauses/cls-001"}, {http.MethodPost, "/v1/clauses/cls-001/submit-legal-review"},
		{http.MethodPost, "/v1/clauses/cls-001/approve"}, {http.MethodPost, "/v1/clauses/cls-001/activate"},
		{http.MethodPost, "/v1/clauses/cls-001/retire"}, {http.MethodPost, "/v1/clauses/cls-001/supersede"},
		{http.MethodPost, "/v1/clauses/cls-001/new-version"}, {http.MethodPut, "/v1/clauses/cls-001/metadata"},
		{http.MethodPut, "/v1/templates/t"}, {http.MethodPost, "/v1/templates/t/approve"},
		{http.MethodPost, "/v1/templates/t/archive"}, {http.MethodPut, "/v1/clause-templates/t"},
		{http.MethodPost, "/v1/deviation-rules/d/approve"}, {http.MethodPost, "/v1/deviation-rules/d/reject"},
		{http.MethodPost, "/v1/deviation-rules/d/retire"},
	} {
		req := httptest.NewRequest(p.method, p.path, strings.NewReader("{}"))
		req.Header.Set("X-Expected-Version", "0")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s %s = %d, want 400", p.method, p.path, w.Code)
		}
	}
}
