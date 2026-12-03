package authz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	svcenvelope "zoiko.io/governance-decision-log-svc/internal/envelope"
)

// authorization-svc answers per X-Tenant-Id (a role counts only in its own
// tenant), so the decision cache must not carry one tenant's answer to
// another. On 3 Dec 2026 authorization-svc's relay had records of two tenants
// in one batch: the first tenant's DENY was cached under principal|entity|
// action and refused the other tenant's records without asking.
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
	c := NewClientWithHTTPClient(srv.URL, zap.NewNop(), srv.Client())

	inTenant := func(tenant string) context.Context {
		return svcenvelope.WithEnvelope(context.Background(), svcenvelope.Envelope{TenantID: tenant})
	}

	if err := c.CheckAllowed(inTenant("tenant-b"), "svc-authorization", "PLATFORM", "GOVERNANCE_DECISION_RECORD"); !errors.Is(err, ErrDenied) {
		t.Fatalf("tenant-b: %v, want ErrDenied", err)
	}
	if err := c.CheckAllowed(inTenant("tenant-a"), "svc-authorization", "PLATFORM", "GOVERNANCE_DECISION_RECORD"); err != nil {
		t.Fatalf("tenant-a was answered with tenant-b's cached decision: %v", err)
	}
	if calls != 2 {
		t.Fatalf("authorization-svc asked %d times, want 2 (one per tenant)", calls)
	}
	// Within a tenant the cache still answers.
	if err := c.CheckAllowed(inTenant("tenant-a"), "svc-authorization", "PLATFORM", "GOVERNANCE_DECISION_RECORD"); err != nil || calls != 2 {
		t.Fatalf("same tenant again: err %v, calls %d, want a cache hit", err, calls)
	}
}
