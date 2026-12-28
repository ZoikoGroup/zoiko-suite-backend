package config

import (
	"testing"
	"time"
)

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

func TestParseOverdueRepeatInterval(t *testing.T) {
	if d, err := ParseOverdueRepeatInterval(""); err != nil || d != 0 {
		t.Fatalf("unset must mean no repeat (there is no default): %v %v", d, err)
	}
	if d, err := ParseOverdueRepeatInterval(" 24h "); err != nil || d != 24*time.Hour {
		t.Fatalf("24h: %v %v", d, err)
	}
	for _, ok := range []string{"1h", "720h"} {
		if _, err := ParseOverdueRepeatInterval(ok); err != nil {
			t.Fatalf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"59m", "721h", "0", "-1h", "soon", "24", "31d"} {
		if _, err := ParseOverdueRepeatInterval(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}
