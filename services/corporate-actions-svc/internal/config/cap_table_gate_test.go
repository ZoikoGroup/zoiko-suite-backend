package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseCapTableGate_DefaultsToShadowAndInventsNoAge(t *testing.T) {
	g, err := ParseCapTableGate(env(nil))
	if err != nil || g.Require || g.MaxAgeDecided || g.MaxAge != 0 {
		t.Fatalf("defaults: %+v %v", g, err)
	}
	if strings.Join(g.ActionTypes, ",") != "SHARE_ISSUANCE,SHARE_BUYBACK,DIVIDEND_DECLARATION" {
		t.Fatalf("default gated types: %v", g.ActionTypes)
	}
	g, err = ParseCapTableGate(env(map[string]string{"REQUIRE_CERTIFIED_CAP_TABLE": "  "}))
	if err != nil || g.Require {
		t.Fatalf("blank is false: %+v %v", g, err)
	}
}

func TestParseCapTableGate_StrictBool(t *testing.T) {
	for _, bad := range []string{"1", "yes", "on", "enabled", "tru"} {
		if _, err := ParseCapTableGate(env(map[string]string{"REQUIRE_CERTIFIED_CAP_TABLE": bad})); err == nil {
			t.Errorf("%q must fail startup", bad)
		}
	}
	for _, v := range []string{"TRUE", " true ", "True"} {
		g, err := ParseCapTableGate(env(map[string]string{"REQUIRE_CERTIFIED_CAP_TABLE": v, "CAP_TABLE_CERTIFICATION_MAX_AGE": "NONE"}))
		if err != nil || !g.Require {
			t.Errorf("%q: %+v %v", v, g, err)
		}
	}
	if g, err := ParseCapTableGate(env(map[string]string{"REQUIRE_CERTIFIED_CAP_TABLE": "false"})); err != nil || g.Require {
		t.Fatalf("false: %+v %v", g, err)
	}
}

func TestParseCapTableGate_EnforcingRefusesToStartWithoutAnExplicitMaxAgeDecision(t *testing.T) {
	_, err := ParseCapTableGate(env(map[string]string{"REQUIRE_CERTIFIED_CAP_TABLE": "true"}))
	if err == nil || !strings.Contains(err.Error(), "CAP_TABLE_CERTIFICATION_MAX_AGE") {
		t.Fatalf("enforcing without a max-age decision must fail startup: %v", err)
	}
	g, err := ParseCapTableGate(env(map[string]string{"REQUIRE_CERTIFIED_CAP_TABLE": "true", "CAP_TABLE_CERTIFICATION_MAX_AGE": "none"}))
	if err != nil || !g.MaxAgeDecided || g.MaxAge != 0 {
		t.Fatalf("NONE is an explicit decision: %+v %v", g, err)
	}
	g, err = ParseCapTableGate(env(map[string]string{"REQUIRE_CERTIFIED_CAP_TABLE": "true", "CAP_TABLE_CERTIFICATION_MAX_AGE": "720h"}))
	if err != nil || !g.MaxAgeDecided || g.MaxAge != 720*time.Hour {
		t.Fatalf("duration: %+v %v", g, err)
	}
	for _, bad := range []string{"0", "-1h", "soon", "0s"} {
		if _, err := ParseCapTableGate(env(map[string]string{"CAP_TABLE_CERTIFICATION_MAX_AGE": bad})); err == nil {
			t.Errorf("max age %q must be refused even in shadow", bad)
		}
	}
}

func TestParseCapTableGate_ActionTypes(t *testing.T) {
	g, err := ParseCapTableGate(env(map[string]string{"CAP_TABLE_GATED_ACTION_TYPES": "MERGER, SHARE_ISSUANCE,MERGER"}))
	if err != nil || strings.Join(g.ActionTypes, ",") != "MERGER,SHARE_ISSUANCE" {
		t.Fatalf("%+v %v", g, err)
	}
	for _, bad := range []string{"NOT_A_TYPE", "MERGER,,SHARE_ISSUANCE", "merger"} {
		if _, err := ParseCapTableGate(env(map[string]string{"CAP_TABLE_GATED_ACTION_TYPES": bad})); err == nil {
			t.Errorf("%q must fail startup", bad)
		}
	}
}
