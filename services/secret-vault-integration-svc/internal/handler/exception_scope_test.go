package handler_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/secret-vault-integration-svc/internal/domain"
)

// Found live on 3 Dec 2026: the register and the break-glass gate both read
// shared-secret exceptions with no tenant, so the store (RLS app.tenant_id "")
// returned GLOBAL rows only. An exception a tenant registered for itself was
// invisible to its own list, and emergency retrieval answered
// no_active_exception while it was ACTIVE: break-glass could never open.

func TestListSharedSecretExceptions_ReadsTheCallersTenant(t *testing.T) {
	s := &stubStore{}
	req := authed(httptest.NewRequest(http.MethodGet, "/v1/shared-secret-exceptions", nil))
	w := httptest.NewRecorder()
	defaultRouter(s).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if s.exceptionFilter.TenantID == nil || *s.exceptionFilter.TenantID != testTenant {
		t.Fatalf("the register must be read in the caller's tenant (global rows plus its own), got %v", s.exceptionFilter.TenantID)
	}
}

func TestEmergencyRetrieval_ReadsTheCallersTenantExceptions(t *testing.T) {
	tenant := testTenant
	ex := activeEx("kv/db", "approver-2")
	ex.TenantID = &tenant
	s := erStore(ex)
	v := &stubVault{getMaterial: []byte("top-secret")}
	w := postER(newTestRouter(s, v, &stubPublisher{}), `{"request_id":"er-1","reason":"incident"}`)
	if s.exceptionFilter.TenantID == nil || *s.exceptionFilter.TenantID != testTenant {
		t.Fatalf("the break-glass gate must look up exceptions in the caller's tenant, got %v", s.exceptionFilter.TenantID)
	}
	if w.Code != http.StatusOK || v.getMaterialCalls != 1 {
		t.Fatalf("an ACTIVE exception of the caller's own tenant must open break-glass: %d %s", w.Code, w.Body.String())
	}
}

func TestEmergencyRetrieval_AnotherTenantsExceptionDoesNotUnlock(t *testing.T) {
	other := "22222222-2222-2222-2222-222222222222"
	ex := activeEx("kv/db", "approver-2")
	ex.TenantID = &other
	s := erStore(ex)
	v := &stubVault{getMaterial: []byte("top-secret")}
	w := postER(newTestRouter(s, v, &stubPublisher{}), `{"request_id":"er-1","reason":"incident"}`)
	if w.Code != http.StatusForbidden || v.getMaterialCalls != 0 {
		t.Fatalf("another tenant's exception must not open break-glass: %d %s (vault calls %d)", w.Code, w.Body.String(), v.getMaterialCalls)
	}
}

// openapi.yaml: "403 tenant_scope_mismatch if a tenant_id names another
// tenant". The handler had no such check, so a caller in one tenant could open
// a break-glass window for another (201, found live).
func TestCreateSharedSecretException_ForeignTenantRefused(t *testing.T) {
	s := &stubStore{exceptionResult: &domain.SharedSecretException{ExceptionID: "x"}, exceptionCreated: true}
	body := `{"secret_path":"kv/db","reason":"r","evidence_reference":"INC-1","tenant_id":"22222222-2222-2222-2222-222222222222","expires_at":"2099-01-01T00:00:00Z"}`
	req := authed(httptest.NewRequest(http.MethodPost, "/v1/shared-secret-exceptions", bytes.NewBufferString(body)))
	w := httptest.NewRecorder()
	defaultRouter(s).ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "tenant_scope_mismatch") {
		t.Fatalf("expected 403 tenant_scope_mismatch, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateSharedSecretException_OwnTenantAccepted(t *testing.T) {
	tenant := testTenant
	s := &stubStore{exceptionResult: &domain.SharedSecretException{ExceptionID: "x", TenantID: &tenant, RecordVersion: 1}, exceptionCreated: true}
	body := `{"secret_path":"kv/db","reason":"r","evidence_reference":"INC-1","tenant_id":"` + testTenant + `","expires_at":"2099-01-01T00:00:00Z"}`
	req := authed(httptest.NewRequest(http.MethodPost, "/v1/shared-secret-exceptions", bytes.NewBufferString(body)))
	w := httptest.NewRecorder()
	defaultRouter(s).ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for the caller's own tenant, got %d: %s", w.Code, w.Body.String())
	}
}

// API-3: every mutation answers the aggregate's new ETag so the next write can
// send If-Match. Lease revoke answered none, so a client could not chain a
// second call without re-reading the lease.
func TestRevokeLease_AnswersTheNewETag(t *testing.T) {
	tenant := testTenant
	s := &stubStore{
		findLeaseResult:         &domain.SecretLease{LeaseID: "44444444-0000-4000-8000-0000000000aa", TenantID: &tenant, Status: "GRANTED", RecordVersion: 1},
		revokeLeaseResult:       &domain.SecretLease{LeaseID: "44444444-0000-4000-8000-0000000000aa", TenantID: &tenant, Status: "REVOKED", RecordVersion: 2},
		revokeLeaseTransitioned: true,
	}
	req := authed(httptest.NewRequest(http.MethodPost, "/v1/secrets/leases/44444444-0000-4000-8000-0000000000aa/revoke", bytes.NewBufferString(`{}`)))
	req.Header.Set("If-Match", `"v1"`)
	w := httptest.NewRecorder()
	defaultRouter(s).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("ETag"); got != `"v2"` {
		t.Fatalf(`expected ETag "v2" after the revoke, got %q`, got)
	}
}

// The EMERGENCY_RETRIEVAL row was written with tenant_id NULL while the audit
// log is read in the caller's tenant, so the most sensitive act this service
// allows appeared in nobody's audit trail (found live 3 Dec 2026; the same
// defect the ROTATED row once had).
func TestEmergencyRetrieval_EvidenceIsBoundToTheCallersTenant(t *testing.T) {
	s := erStore(activeEx("kv/db", "approver-2"))
	v := &stubVault{getMaterial: []byte("top-secret")}
	w := postER(newTestRouter(s, v, &stubPublisher{}), `{"request_id":"er-1","reason":"incident"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var found bool
	for _, e := range s.auditEntries {
		if e.EventType == "EMERGENCY_RETRIEVAL" {
			found = true
			if e.TenantID == nil || *e.TenantID != testTenant {
				t.Fatalf("EMERGENCY_RETRIEVAL must carry the caller's tenant, got %v", e.TenantID)
			}
		}
	}
	if !found {
		t.Fatal("no EMERGENCY_RETRIEVAL audit entry was recorded")
	}
}
