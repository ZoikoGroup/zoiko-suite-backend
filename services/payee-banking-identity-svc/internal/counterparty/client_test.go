package counterparty

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

// counterparty-management-svc answers 401 to a read that names no actor. The lookup must
// carry the caller's principal, or every destination proposal fails as "unavailable".
func TestGetPartyForwardsTheCallersPrincipal(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"counterparty_id":"cp-1","legal_entity_id":"le-1","status":"ACTIVE"}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	if _, err := c.GetParty(context.Background(), "tenant-1", "principal-1", "le-1", "cp-1"); err != nil {
		t.Fatalf("GetParty: %v", err)
	}
	if got.Get("X-Principal-Id") != "principal-1" {
		t.Fatalf("X-Principal-Id = %q, want the caller's principal", got.Get("X-Principal-Id"))
	}
	if got.Get("X-Tenant-Id") != "tenant-1" || got.Get("X-Legal-Entity-Id") != "le-1" {
		t.Fatalf("tenant/entity headers not forwarded: %v", got)
	}
}
