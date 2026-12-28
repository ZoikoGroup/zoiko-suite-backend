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

func TestParseDueSoonWindow(t *testing.T) {
	if d, err := ParseDueSoonWindow(""); err != nil || d != DefaultDueSoonWindow {
		t.Fatalf("default: %v %v", d, err)
	}
	if d, err := ParseDueSoonWindow("48h"); err != nil || d.Hours() != 48 {
		t.Fatalf("48h: %v %v", d, err)
	}
	for _, in := range []string{"soon", "30m", "0", "-1h", "721h"} {
		if _, err := ParseDueSoonWindow(in); err == nil {
			t.Errorf("%q must refuse startup", in)
		}
	}
}
