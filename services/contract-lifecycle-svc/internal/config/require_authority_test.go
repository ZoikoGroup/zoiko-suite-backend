package config

import "testing"

func TestParseRequireAuthorityProfile(t *testing.T) {
	for raw, want := range map[string]bool{"": false, " ": false, "false": false, "true": true, " true ": true} {
		got, err := parseRequireAuthorityProfile(raw)
		if err != nil || got != want {
			t.Errorf("%q: got %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"TRUE", "yes", "1", "on", "ture"} {
		if _, err := parseRequireAuthorityProfile(raw); err == nil {
			t.Errorf("%q must refuse startup, not silently mean false", raw)
		}
	}
}
