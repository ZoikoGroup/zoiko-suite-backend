package authz

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	svcenvelope "zoiko.io/configuration-feature-flag-svc/internal/envelope"
)

// authorization-svc answers per X-Tenant-Id, so the decision cache must not
// carry one tenant's answer to another (3 Dec 2026, same defect as
// governance-decision-log-svc).
func TestDecisionCacheIsPerTenant(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("X-Tenant-Id") == "tenant-a" {
			_, _ = w.Write([]byte(`{"decision_outcome":"GRANTED"}`))
			return
		}
		_, _ = w.Write([]byte(`{"decision_outcome":"DENIED","decision_basis":"no_grant"}`))
	}))
	defer srv.Close()
	c := NewHTTPClientWithHTTPClient(srv.URL, srv.Client(), zap.NewNop())
	in := func(tenant string) context.Context {
		return svcenvelope.WithEnvelope(context.Background(), svcenvelope.Envelope{TenantID: tenant})
	}
	if err := c.CheckAllowed(in("tenant-b"), "p-1", "e-1", "CONFIG_READ"); err == nil {
		t.Fatal("tenant-b: allowed, want denied")
	}
	if err := c.CheckAllowed(in("tenant-a"), "p-1", "e-1", "CONFIG_READ"); err != nil {
		t.Fatalf("tenant-a was answered with tenant-b's cached decision: %v", err)
	}
	if calls != 2 {
		t.Fatalf("authorization-svc asked %d times, want 2 (one per tenant)", calls)
	}
}
