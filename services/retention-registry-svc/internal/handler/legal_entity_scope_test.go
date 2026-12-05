package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/retention-registry-svc/internal/domain"
)

// authorization-svc answers only for a real legal entity or the platform scope;
// a tenant id as the scope is refused 403 tenant_scope_mismatch. These tests pin
// the scope each kind of write authorizes against.

func newScopedHandler() (*Handler, *stubStore, *stubAuthz) {
	logger, _ := zap.NewDevelopment()
	st := &stubStore{}
	az := &stubAuthz{}
	return New(st, &stubPublisher{}, az, logger), st, az
}

func holdBody(tenant string) domain.CreateLegalHoldRequest {
	return domain.CreateLegalHoldRequest{ScopeDescription: "matter 1", Authority: "Court", TenantID: tenant}
}

func TestTenantScopedWrite_AuthorizesAgainstTheCallersLegalEntity_NotTheTenant(t *testing.T) {
	h, st, az := newScopedHandler()
	w := httptest.NewRecorder()
	newTestRouter(h).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/legal-holds", holdBody(tenantA)))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d — %s", w.Code, w.Body.String())
	}
	if len(az.scopes) != 1 || az.scopes[0] != testEntity {
		t.Fatalf("expected one check against the legal entity %s, got %v", testEntity, az.scopes)
	}
	if az.scopes[0] == tenantA {
		t.Fatalf("a tenant id must never be the authorization scope")
	}
	if len(st.holds) != 1 {
		t.Fatalf("expected the hold to be stored, got %d", len(st.holds))
	}
}

func TestTenantScopedWrite_WithoutLegalEntity_Is400_NothingCheckedOrStored(t *testing.T) {
	for _, header := range []string{"", "not-a-uuid", "   "} {
		h, st, az := newScopedHandler()
		req := buildRequest(http.MethodPost, "/v1/legal-holds", holdBody(tenantA))
		if header == "" {
			req.Header.Del("X-Legal-Entity-Id")
		} else {
			req.Header.Set("X-Legal-Entity-Id", header)
		}
		w := httptest.NewRecorder()
		newTestRouter(h).ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("header %q: expected 400, got %d — %s", header, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "X-Legal-Entity-Id") {
			t.Fatalf("the refusal must name the missing header: %s", w.Body.String())
		}
		if len(az.scopes) != 0 || len(st.holds) != 0 {
			t.Fatalf("header %q: nothing may be checked or stored, got %v / %d", header, az.scopes, len(st.holds))
		}
	}
}

func TestPlatformWideWrite_AuthorizesAgainstThePlatformScope_NeedsNoLegalEntity(t *testing.T) {
	h, _, az := newScopedHandler()
	req := buildRequestAs(http.MethodPost, "/v1/legal-holds", holdBody(""), tenantA)
	req.Header.Del("X-Legal-Entity-Id")
	w := httptest.NewRecorder()
	newTestRouter(h).ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d — %s", w.Code, w.Body.String())
	}
	if len(az.scopes) != 1 || az.scopes[0] != platformScopeID {
		t.Fatalf("expected one check against the platform scope, got %v", az.scopes)
	}
}
