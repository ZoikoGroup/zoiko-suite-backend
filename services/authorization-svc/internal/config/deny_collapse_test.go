package config

import (
	"testing"
	"time"
)

// AUTHZ_LEDGER_DENY_COLLAPSE_WINDOW (000051, 16 Dec 2026): default 5m, "0"
// turns collapsing off, a bad value keeps the default.
func TestEnvDurationOr_DenyCollapseWindow(t *testing.T) {
	const key = "AUTHZ_LEDGER_DENY_COLLAPSE_WINDOW"
	cases := map[string]time.Duration{"": 5 * time.Minute, "0": 0, "90s": 90 * time.Second, "10m": 10 * time.Minute, "soon": 5 * time.Minute, "-1m": 5 * time.Minute}
	for v, want := range cases {
		t.Setenv(key, v)
		if got := envDurationOr(key, 5*time.Minute); got != want {
			t.Errorf("%q: got %s, want %s", v, got, want)
		}
	}
}
