package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-13: ZS-API-001 §10. Missing If-Match is 428, a malformed, weak, list or wildcard one is 412, and a good one
// hands its version to the store through the context.
func TestIfMatch_Preconditions(t *testing.T) {
	var got int64
	var called bool
	next := func(w http.ResponseWriter, r *http.Request) {
		called = true
		got, _ = domain.ExpectedVersion(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}
	h := ifMatch(next)

	for _, tc := range []struct {
		header string
		code   int
		want   int64
	}{
		{"", http.StatusPreconditionRequired, 0},
		{"   ", http.StatusPreconditionRequired, 0},
		{`"7"`, http.StatusNoContent, 7},
		{`7`, http.StatusNoContent, 7},
		{` "12" `, http.StatusNoContent, 12},
		{`W/"7"`, http.StatusPreconditionFailed, 0},
		{`"7", "8"`, http.StatusPreconditionFailed, 0},
		{`*`, http.StatusPreconditionFailed, 0},
		{`"0"`, http.StatusPreconditionFailed, 0},
		{`"-3"`, http.StatusPreconditionFailed, 0},
		{`"abc"`, http.StatusPreconditionFailed, 0},
		{`""`, http.StatusPreconditionFailed, 0},
		{`"7`, http.StatusPreconditionFailed, 0},
		{`99999999999999999999`, http.StatusPreconditionFailed, 0},
	} {
		called, got = false, 0
		req := httptest.NewRequest(http.MethodPost, "/x", nil)
		if tc.header != "" {
			req.Header.Set("If-Match", tc.header)
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != tc.code {
			t.Fatalf("If-Match %q: got %d (%s), want %d", tc.header, rec.Code, rec.Body.String(), tc.code)
		}
		if tc.code == http.StatusNoContent && (!called || got != tc.want) {
			t.Fatalf("If-Match %q: handler called=%v with version %d, want %d", tc.header, called, got, tc.want)
		}
		if tc.code != http.StatusNoContent && called {
			t.Fatalf("If-Match %q: the command ran despite the precondition failing", tc.header)
		}
		wantCode := map[int]string{http.StatusPreconditionRequired: "precondition_required", http.StatusPreconditionFailed: "stale_version"}[tc.code]
		if wantCode != "" && !strings.Contains(rec.Body.String(), wantCode) {
			t.Fatalf("If-Match %q: body %s lacks %s", tc.header, rec.Body.String(), wantCode)
		}
	}
}

func TestSetETag(t *testing.T) {
	rec := httptest.NewRecorder()
	setETag(rec, 7)
	if rec.Header().Get("ETag") != `"7"` {
		t.Fatalf("ETag %q", rec.Header().Get("ETag"))
	}
	rec = httptest.NewRecorder()
	setETag(rec, 0)
	if _, ok := rec.Header()["Etag"]; ok {
		t.Fatal("a zero version must not produce an ETag")
	}
}
