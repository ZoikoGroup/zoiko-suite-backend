package authz

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

// ProbeAllowed tells authorization-svc the check is one of several
// alternatives ("probe": true), so its DENY is not relayed to the ledger;
// CheckAllowed never sends the flag. A probe's answer is cached apart from a
// plain check's, so a cached probe can never stand in for the plain check
// whose DENY must reach the ledger (walkthrough F1, 15 Dec 2026).
func TestProbeAllowed_SendsTheProbeFlag_CheckAllowedDoesNot(t *testing.T) {
	var probes []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		p, _ := body["probe"].(bool)
		probes = append(probes, p)
		_, _ = w.Write([]byte(`{"decision_outcome":"DENIED","decision_basis":"no_grant"}`))
	}))
	defer srv.Close()
	c := NewClientWithHTTPClient(srv.URL, zap.NewNop(), srv.Client())
	ctx := context.Background()

	_ = c.ProbeAllowed(ctx, "p-1", "entity-1", "GOVERNANCE_DECISION_READ")
	_ = c.CheckAllowed(ctx, "p-1", "entity-1", "GOVERNANCE_DECISION_READ")
	if len(probes) != 2 || !probes[0] || probes[1] {
		t.Fatalf("probe flags sent %v, want [true false]: a plain check answered from the probe's cache would keep its DENY out of the ledger", probes)
	}
}
