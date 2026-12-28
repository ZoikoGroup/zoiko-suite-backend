package config

import "testing"

func TestParseStrictFlag(t *testing.T) {
	for in, want := range map[string]bool{"": false, "false": false, "true": true} {
		if got, err := parseStrictFlag("X", in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"1", "TRUE", "yes", "on"} {
		if _, err := parseStrictFlag("X", in); err == nil {
			t.Errorf("%q must refuse startup", in)
		}
	}
}
