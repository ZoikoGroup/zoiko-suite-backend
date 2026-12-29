package handler_test

// The tenant-administration reads (9 Dec 2026, doc 05 §3.1) ask
// AuthorizeTenantRead before reading. Phase 2 (RG-2, same day) gates the entity
// directory with AuthorizeEntityRead and the reference / master data with
// AuthorizeMasterDataRead: see entity_read_test.go.

import (
	"net/http"
	"testing"

	"zoiko.io/tenant-entity-registry-svc/internal/registry"
)

var tenantReads = []string{
	"/v1/tenants/" + tenantID,
	"/v1/tenants/" + tenantID + "/defaults",
	"/v1/tenants/" + tenantID + "/host-bindings",
	"/v1/tenants/" + tenantID + "/lifecycle-history",
	"/v1/tenants/" + tenantID + "/workspaces",
	"/v1/tenants/" + tenantID + "/residency-region",
	"/v1/workspaces/" + wsID,
	"/v1/registry/summary",
}

func TestTenantReads_RefusedWithoutTheReadPermission(t *testing.T) {
	r := newRouter(&stubSvc{readErr: registry.ErrUnauthorized})
	for _, path := range tenantReads {
		if rr := do(r, http.MethodGet, path, ""); rr.Code != http.StatusForbidden {
			t.Errorf("GET %s without TENANT_READ: got %d, want 403: %s", path, rr.Code, rr.Body.String())
		}
	}
}

func TestTenantReads_NobodyIdentifiedIs401(t *testing.T) {
	r := newRouter(&stubSvc{readErr: registry.ErrUnauthenticated})
	for _, path := range tenantReads {
		if rr := do(r, http.MethodGet, path, ""); rr.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with nobody identified: got %d, want 401", path, rr.Code)
		}
	}
}

func TestTenantReads_FailClosedWhenAuthorizationIsDown(t *testing.T) {
	r := newRouter(&stubSvc{readErr: registry.ErrServiceUnavailable})
	if rr := do(r, http.MethodGet, "/v1/tenants/"+tenantID, ""); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("authorization down: got %d, want 503", rr.Code)
	}
}

func TestTenantReads_TheEntityListAsksForEntityReadNotTenantRead(t *testing.T) {
	r := newRouter(&stubSvc{readErr: registry.ErrUnauthorized})
	if rr := do(r, http.MethodGet, "/v1/tenants/"+tenantID+"/entities", ""); rr.Code == http.StatusForbidden {
		t.Fatalf("the entity list asked for TENANT_READ; it is guarded by ENTITY_READ: %s", rr.Body.String())
	}
}
