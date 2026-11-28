package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/handler"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
)

// Audit #11: the legacy /v1/postings write routes are deprecated in favour of the accounting kernel, say so on every
// response, and are counted per caller so the remaining callers are known.
func TestLegacyPostingRoutesAreDeprecatedAndCounted(t *testing.T) {
	type call struct{ route, channel string }
	var calls []call
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubClose{}, zap.NewNop()).
		WithLegacyPostingObserver(func(route, ch string) { calls = append(calls, call{route, ch}) })
	handler.RegisterRoutes(r, h)

	send := func(path, channel string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("X-Tenant-Id", testTenantID)
		req.Header.Set("X-Principal-Id", "svc")
		req.Header.Set("Content-Type", "application/json")
		if channel != "" {
			req.Header.Set("X-Source-Channel", channel)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	for _, c := range []struct{ path, route, channel, want string }{
		{"/v1/postings/events", "events", "accounts-receivable-svc", "accounts-receivable-svc"},
		{"/v1/postings/journals", "journals", "", "unknown"},
		{"/v1/postings/reversals", "reversals", "Weird Channel!*", "other"},
	} {
		rec := send(c.path, c.channel)
		if rec.Header().Get("Deprecation") != "true" || !strings.Contains(rec.Header().Get("Link"), `</v1/accounting-events>; rel="successor-version"`) {
			t.Fatalf("%s: %v", c.path, rec.Header())
		}
		if last := calls[len(calls)-1]; last.route != c.route || last.channel != c.want {
			t.Fatalf("%s counted as %+v", c.path, last)
		}
	}
	// the kernel path is not deprecated
	if rec := send("/v1/journals/", "x"); rec.Header().Get("Deprecation") != "" {
		t.Fatalf("a non-legacy route is not marked deprecated: %v", rec.Header())
	}
	if len(calls) != 3 {
		t.Fatalf("only the legacy routes are counted: %+v", calls)
	}
}
