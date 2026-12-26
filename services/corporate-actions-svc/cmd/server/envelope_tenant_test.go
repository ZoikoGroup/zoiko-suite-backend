package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func envelopeRequest(path string, withEntity, withIdem bool) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.Header.Set("X-Tenant-Id", "t1")
	r.Header.Set("X-Principal-Id", "p1")
	r.Header.Set("X-Request-Id", "req-1")
	r.Header.Set("X-Correlation-ID", "corr-1")
	r.Header.Set("X-Source-Channel", "api")
	if withEntity {
		r.Header.Set("X-Legal-Entity-Id", "le-1")
	}
	if withIdem {
		r.Header.Set("Idempotency-Key", "idem-1")
	}
	return r
}

// Tenant-wide containment acts on the tenant, so it needs no legal entity; every other material write still does, and
// the tenant-wide routes still need an idempotency key.
func TestEnvelope_TenantWideRoutesNeedNoLegalEntity_OthersStillDo(t *testing.T) {
	h := envelopeMiddleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, tc := range []struct {
		path         string
		entity, idem bool
		want         int
	}{
		{"/v1/tenant-containment", false, true, http.StatusNoContent},
		{"/v1/tenant-containment/tcsw-1/restore", false, true, http.StatusNoContent},
		{"/v1/tenant-containment/tcsw-1/restore", false, false, http.StatusBadRequest},
		{"/v1/containment-switches", false, true, http.StatusBadRequest},
		{"/v1/share-classes/c-1/filings/f-1/acknowledge", false, true, http.StatusBadRequest},
		{"/v1/containment-switches", true, true, http.StatusNoContent},
		{"/v1/tenant-containmentX", false, true, http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, envelopeRequest(tc.path, tc.entity, tc.idem))
		if w.Code != tc.want {
			t.Fatalf("%s entity=%v idem=%v: %d, want %d (%s)", tc.path, tc.entity, tc.idem, w.Code, tc.want, w.Body.String())
		}
	}
}
