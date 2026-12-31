package config

import "testing"

func TestParseRequireExpectedVersion(t *testing.T) {
	for in, want := range map[string]bool{"": false, " ": false, "false": false, "true": true, " true ": true} {
		got, err := parseRequireExpectedVersion(in)
		if err != nil || got != want {
			t.Fatalf("%q: got %v, %v; want %v", in, got, err, want)
		}
	}
	// a typo must refuse startup, not silently leave the guard off
	for _, in := range []string{"True", "TRUE", "1", "yes", "ture", "on", "0"} {
		if _, err := parseRequireExpectedVersion(in); err == nil {
			t.Fatalf("%q was accepted", in)
		}
	}
}
