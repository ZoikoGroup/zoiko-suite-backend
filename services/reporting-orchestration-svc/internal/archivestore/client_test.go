package archivestore

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

// audit-event-store-svc owns archives per tenant and refuses a lookup with no
// tenant (401 tenant_required). This test stands in for it: it answers only when
// the tenant and principal both arrive, so a client that omits either fails here
// instead of failing every export build in a running stack.
func TestGetArchiveSendsTenantAndPrincipal(t *testing.T) {
	var gotPath, gotTenant, gotPrincipal, gotCorrelation string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTenant = r.Header.Get("X-Tenant-Id")
		gotPrincipal = r.Header.Get("X-Principal-Id")
		gotCorrelation = r.Header.Get("X-Correlation-ID")
		if gotTenant == "" || gotPrincipal == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"archive_id":"archive-1","from_sequence":1,"to_sequence":5,"event_count":5,"archive_digest":"abc"}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	a, err := c.GetArchive(t.Context(), "archive-1", "tenant-1", "principal-1", "corr-1")
	if err != nil {
		t.Fatalf("GetArchive: %v", err)
	}
	if a.ArchiveID != "archive-1" || a.EventCount != 5 {
		t.Fatalf("unexpected archive: %+v", a)
	}
	if gotPath != "/v1/archives/archive-1" {
		t.Errorf("path = %q", gotPath)
	}
	if gotTenant != "tenant-1" || gotPrincipal != "principal-1" || gotCorrelation != "corr-1" {
		t.Errorf("headers: tenant=%q principal=%q correlation=%q", gotTenant, gotPrincipal, gotCorrelation)
	}
}

func TestGetArchiveFailsClosed(t *testing.T) {
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer refuse.Close()
	if _, err := NewHTTPClient(refuse.URL, zap.NewNop()).GetArchive(t.Context(), "a", "t", "p", "c"); !errors.Is(err, ErrArchiveServiceUnavailable) {
		t.Errorf("a refusal must fail closed, got %v", err)
	}

	// An answer about a different archive is not the archive asked for.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"archive_id":"someone-else","archive_digest":"abc"}`))
	}))
	defer other.Close()
	if _, err := NewHTTPClient(other.URL, zap.NewNop()).GetArchive(t.Context(), "a", "t", "p", "c"); !errors.Is(err, ErrArchiveServiceUnavailable) {
		t.Errorf("a mismatched archive id must fail closed, got %v", err)
	}
}
