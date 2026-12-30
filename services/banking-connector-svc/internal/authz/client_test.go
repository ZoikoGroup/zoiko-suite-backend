package authz

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"zoiko.io/banking-connector-svc/internal/middleware"
)

// authzStub answers like authorization-svc: it needs a tenant to decide a platform-scope approval, and grants only in tenant-a.
func authzStub(t *testing.T, calls *atomic.Int32) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		outcome := "DENIED"
		switch r.Header.Get("X-Tenant-Id") {
		case "":
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case "tenant-foreign":
			w.WriteHeader(http.StatusForbidden)
			return
		case "tenant-a":
			outcome = "GRANTED"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"decision_outcome": outcome})
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL)
}

func check(c *Client, tenant string) error {
	ctx := context.Background()
	if tenant != "" {
		ctx = middleware.WithTenant(ctx, tenant)
	}
	return c.CheckAllowed(ctx, "approver", "PLATFORM", "BANKING_RAIL_CALENDAR_APPROVE")
}

func TestCheckAllowed_NamesTheCallersTenant(t *testing.T) {
	var calls atomic.Int32
	if err := check(authzStub(t, &calls), "tenant-a"); err != nil {
		t.Fatalf("a granted approval in the caller's tenant: %v", err)
	}
}

// One principal can hold a grant in one tenant and not in another, so a cached decision answers only for its own tenant.
func TestCheckAllowed_CachesPerTenant(t *testing.T) {
	var calls atomic.Int32
	c := authzStub(t, &calls)
	if err := check(c, "tenant-a"); err != nil {
		t.Fatalf("tenant-a: %v", err)
	}
	if err := check(c, "tenant-b"); !errors.Is(err, ErrAuthorizationDenied) {
		t.Fatalf("tenant-b got tenant-a's cached grant: %v", err)
	}
	if err := check(c, "tenant-a"); err != nil {
		t.Fatalf("tenant-a again: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("authorization-svc asked %d times, want 2 (the third answer is cached)", n)
	}
}

func TestCheckAllowed_RefusedQuestionIsADenial(t *testing.T) {
	var calls atomic.Int32
	if err := check(authzStub(t, &calls), "tenant-foreign"); !errors.Is(err, ErrAuthorizationDenied) {
		t.Fatalf("authorization-svc's 403 = %v, want a denial", err)
	}
}

// Without a tenant nothing is invented: authorization-svc cannot decide, the caller fails closed, and the outage is not cached.
func TestCheckAllowed_NoTenantFailsClosed(t *testing.T) {
	var calls atomic.Int32
	c := authzStub(t, &calls)
	for i := 0; i < 2; i++ {
		if err := check(c, ""); !errors.Is(err, ErrAuthzServiceUnavailable) {
			t.Fatalf("no tenant = %v, want unavailable", err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("asked %d times, want 2: an unavailable outcome is never cached", n)
	}
}
