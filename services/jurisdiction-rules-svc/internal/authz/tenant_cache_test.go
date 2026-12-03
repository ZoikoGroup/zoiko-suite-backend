package authz

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	svcenvelope "zoiko.io/jurisdiction-rules-svc/internal/envelope"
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
	c := NewHTTPAuthZClient(srv.URL, zap.NewNop())
	envOf := func(tenant string) *svcenvelope.Envelope { return &svcenvelope.Envelope{TenantID: tenant} }
	if err := c.Authorize(context.Background(), "p-1", "e-1", "jurisdiction", "read", envOf("tenant-b")); err == nil {
		t.Fatal("tenant-b: allowed, want denied")
	}
	if err := c.Authorize(context.Background(), "p-1", "e-1", "jurisdiction", "read", envOf("tenant-a")); err != nil {
		t.Fatalf("tenant-a was answered with tenant-b's cached decision: %v", err)
	}
	// The tenant can also come from the request context.
	ctx := svcenvelope.WithEnvelope(context.Background(), svcenvelope.Envelope{TenantID: "tenant-c"})
	if err := c.Authorize(ctx, "p-1", "e-1", "jurisdiction", "read", nil); err == nil {
		t.Fatal("tenant-c: allowed, want denied")
	}
	if calls != 3 {
		t.Fatalf("authorization-svc asked %d times, want 3 (one per tenant)", calls)
	}
}
