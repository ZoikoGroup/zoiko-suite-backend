package config

import (
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, extra map[string]string) (*Config, error) {
	t.Helper()
	for _, k := range []string{"ENVIRONMENT", "ENV", "APP_ENV", "OBLIGATION_REQUIRE_EVIDENCE"} {
		t.Setenv(k, "")
	}
	t.Setenv("EVENT_RESIDENCY_REGION", "eu")
	t.Setenv("DATABASE_URL", "postgres://x/test")
	for k, v := range extra {
		t.Setenv(k, v)
	}
	return Load()
}

func TestLoadRefusesUnsetOrUnknownEnvironment(t *testing.T) {
	if _, err := load(t, nil); err == nil || !strings.Contains(err.Error(), "environment is not set") {
		t.Fatalf("unset: %v", err)
	}
	if _, err := load(t, map[string]string{"ENVIRONMENT": "prodution"}); err == nil {
		t.Fatal("a typo must stop startup")
	}
	if _, err := load(t, map[string]string{"ENVIRONMENT": "dev", "APP_ENV": "prod"}); err == nil {
		t.Fatal("conflicting names must stop startup")
	}
}

func TestLoadForcesEvidenceOn(t *testing.T) {
	cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev"})
	if err != nil || !cfg.RequireEvidence || cfg.Tier != TierDeveloper {
		t.Fatalf("%+v %v", cfg, err)
	}
	if cfg, err = load(t, map[string]string{"ENVIRONMENT": "production", "OBLIGATION_REQUIRE_EVIDENCE": "true"}); err != nil || !cfg.RequireEvidence || cfg.Tier != TierProtected {
		t.Fatalf("%+v %v", cfg, err)
	}
	for _, v := range []string{"false", "0", "no"} {
		if _, err := load(t, map[string]string{"ENVIRONMENT": "dev", "OBLIGATION_REQUIRE_EVIDENCE": v}); err == nil || !strings.Contains(err.Error(), "always enforced") {
			t.Fatalf("%q must refuse startup: %v", v, err)
		}
	}
}

func TestLoadSplitActionsFlagStrict(t *testing.T) {
	cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev"})
	if err != nil || cfg.SplitActionsEnforced {
		t.Fatalf("default must be legacy: %+v %v", cfg, err)
	}
	if cfg, err = load(t, map[string]string{"ENVIRONMENT": "dev", "LEGAL_SPLIT_ACTIONS_ENFORCED": "true"}); err != nil || !cfg.SplitActionsEnforced {
		t.Fatalf("%+v %v", cfg, err)
	}
	if cfg, err = load(t, map[string]string{"ENVIRONMENT": "dev", "LEGAL_SPLIT_ACTIONS_ENFORCED": "false"}); err != nil || cfg.SplitActionsEnforced {
		t.Fatalf("%+v %v", cfg, err)
	}
	for _, v := range []string{"1", "TRUE", "yes", " true", "on"} {
		if _, err := load(t, map[string]string{"ENVIRONMENT": "dev", "LEGAL_SPLIT_ACTIONS_ENFORCED": v}); err == nil {
			t.Fatalf("%q must refuse startup", v)
		}
	}
}

func TestParseStrictPayloadIsStrict(t *testing.T) {
	get := func(v string) func(string) string { return func(string) string { return v } }
	for v, want := range map[string]bool{"": false, "false": false, "true": true} {
		if got, err := ParseStrictPayload(get(v)); err != nil || got != want {
			t.Errorf("%q: %v %v", v, got, err)
		}
	}
	for _, v := range []string{"TRUE", "1", " true", "yes"} {
		if _, err := ParseStrictPayload(get(v)); err == nil {
			t.Errorf("%q must refuse startup", v)
		}
	}
}

func TestParseReviewDueSoon(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	on, w, err := ParseReviewDueSoon(env(nil))
	if err != nil || on || w != DefaultReviewDueSoonWindow {
		t.Fatalf("defaults: %v %v %v", on, w, err)
	}
	on, w, err = ParseReviewDueSoon(env(map[string]string{"CONTAINMENT_REVIEW_DUE_SOON_ENABLED": "true", "CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "36h"}))
	if err != nil || !on || w != 36*time.Hour {
		t.Fatalf("configured: %v %v %v", on, w, err)
	}
	for _, m := range []map[string]string{
		{"CONTAINMENT_REVIEW_DUE_SOON_ENABLED": "TRUE"}, {"CONTAINMENT_REVIEW_DUE_SOON_ENABLED": "1"},
		{"CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "soon"}, {"CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "0"},
		{"CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "-1h"}, {"CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "721h"},
	} {
		if _, _, err := ParseReviewDueSoon(env(m)); err == nil {
			t.Errorf("%v must refuse startup", m)
		}
	}
}

func TestParseReviewOverdueRepeat(t *testing.T) {
	get := func(v string) func(string) string {
		return func(k string) string {
			if k == "CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL" {
				return v
			}
			return ""
		}
	}
	// unset: announce once, there is no default interval
	if d, err := ParseReviewOverdueRepeat(get("")); err != nil || d != 0 {
		t.Fatalf("unset: %v %v", d, err)
	}
	for v, want := range map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour, "720h": 720 * time.Hour} {
		if d, err := ParseReviewOverdueRepeat(get(v)); err != nil || d != want {
			t.Fatalf("%s: %v %v", v, d, err)
		}
	}
	for _, v := range []string{"59m", "1m", "0", "0s", "-6h", "721h", "31d", "6", "abc", "6 hours"} {
		if _, err := ParseReviewOverdueRepeat(get(v)); err == nil {
			t.Fatalf("%q was accepted", v)
		}
	}
	// startup refuses a bad value and carries a good one
	if _, err := load(t, map[string]string{"ENVIRONMENT": "dev", "CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL": "30m"}); err == nil {
		t.Fatal("Load accepted 30m")
	}
	if cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev", "CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL": "12h"}); err != nil || cfg.ReviewOverdueRepeatInterval != 12*time.Hour {
		t.Fatalf("%+v %v", cfg, err)
	}
	if cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev", "CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL": ""}); err != nil || cfg.ReviewOverdueRepeatInterval != 0 {
		t.Fatalf("%+v %v", cfg, err)
	}
}
