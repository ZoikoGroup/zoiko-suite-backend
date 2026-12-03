package handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/tenant-entity-registry-svc/internal/domain"
)

// GET /v1/registry/summary has no {tenantID} in its path: the handler read
// the URL parameter anyway, passed "" to the service, and the scope check
// answered 404 to everyone, so the console's "Registry summary" was always
// unavailable (3 Dec 2026). It is the caller's own tenant.
func TestRegistrySummaryIsForTheCallersTenant(t *testing.T) {
	s := &stubSvc{}
	r := newRouter(s)
	req := httptest.NewRequest(http.MethodGet, "/v1/registry/summary", nil)
	req.Header.Set("X-Correlation-ID", corrID)
	req = req.WithContext(domain.WithTenant(req.Context(), "tenant-77"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP %d, want 200", w.Code)
	}
	if s.gotID != "tenant-77" {
		t.Fatalf("summary asked for tenant %q, want the caller's tenant-77", s.gotID)
	}
}
