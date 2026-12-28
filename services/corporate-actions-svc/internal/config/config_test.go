package config

import (
	"reflect"
	"testing"
	"time"
)

func TestParseWorkloadAllowList(t *testing.T) {
	ok := map[string][]string{
		"":                      nil,
		"   ":                   nil,
		"wl-a":                  {"wl-a"},
		" wl-a , wl-b ":         {"wl-a", "wl-b"},
		"wl-a,wl-b,wl-a, wl-b ": {"wl-a", "wl-b"},
	}
	for in, want := range ok {
		got, err := ParseWorkloadAllowList(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%q: got %v, %v want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"a,,b", "a,", ",a", "a, ,b", ","} {
		if _, err := ParseWorkloadAllowList(in); err == nil {
			t.Fatalf("%q must be rejected", in)
		}
	}
}

func TestLoad_RegistryCallbackWorkloads(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "local")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("ENVIRONMENT", "dev")
	t.Setenv("REGISTRY_CALLBACK_WORKLOADS", "wl-a, wl-b,wl-a")
	c, err := Load()
	if err != nil || !reflect.DeepEqual(c.RegistryCallbackWorkloads, []string{"wl-a", "wl-b"}) {
		t.Fatalf("%v %v", c, err)
	}
	t.Setenv("REGISTRY_CALLBACK_WORKLOADS", "wl-a,,wl-b")
	if _, err := Load(); err == nil {
		t.Fatal("an empty token must fail startup")
	}
	t.Setenv("REGISTRY_CALLBACK_WORKLOADS", "")
	c, err = Load()
	if err != nil || len(c.RegistryCallbackWorkloads) != 0 {
		t.Fatalf("unset must load as empty: %v %v", c, err)
	}
}

func TestLoad_RegistryCallbackAuth(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "local")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("ENVIRONMENT", "dev")
	// unset: loads, with nothing configured (the handler then answers 503)
	c, err := Load()
	if err != nil || len(c.RegistryCallbackKeys) != 0 || c.RegistryCallbackAudience != "" {
		t.Fatalf("unset: %+v %v", c, err)
	}
	k1, k2 := "test-only-key-one-0123456789abcdefghij", "test-only-key-two-0123456789abcdefghij"
	t.Setenv("REGISTRY_CALLBACK_KEYS", "a="+k1+", b="+k2)
	t.Setenv("REGISTRY_CALLBACK_RETIRED_KEYS", "old")
	t.Setenv("REGISTRY_CALLBACK_AUDIENCE", " aud-x ")
	t.Setenv("REGISTRY_CALLBACK_MAX_SKEW", "2m")
	t.Setenv("REGISTRY_CALLBACK_NONCE_TTL", "10m")
	c, err = Load()
	if err != nil || len(c.RegistryCallbackKeys) != 2 || c.RegistryCallbackAudience != "aud-x" || c.RegistryCallbackMaxSkew.Minutes() != 2 ||
		c.RegistryCallbackNonceTTL.Minutes() != 10 || !reflect.DeepEqual(c.RegistryCallbackRetiredKeys, []string{"old"}) {
		t.Fatalf("set: %+v %v", c, err)
	}
	bad := map[string]string{
		"REGISTRY_CALLBACK_KEYS":      "a=short",
		"REGISTRY_CALLBACK_MAX_SKEW":  "soon",
		"REGISTRY_CALLBACK_NONCE_TTL": "1m", // below twice the 2m skew
	}
	for k, v := range bad {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%q must fail startup", k, v)
			}
		})
	}
}

func TestLoad_SplitActionsEnforced_StrictBool(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "local")
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("ENVIRONMENT", "dev")
	c, err := Load()
	if err != nil || c.SplitActionsEnforced {
		t.Fatalf("unset must be false: %v %v", c, err)
	}
	for raw, want := range map[string]bool{"true": true, "FALSE": false, " True ": true} {
		t.Setenv("LEGAL_SPLIT_ACTIONS_ENFORCED", raw)
		if c, err = Load(); err != nil || c.SplitActionsEnforced != want {
			t.Fatalf("%q: %v %v", raw, c, err)
		}
	}
	for _, raw := range []string{"1", "yes", "on", "enforced"} {
		t.Setenv("LEGAL_SPLIT_ACTIONS_ENFORCED", raw)
		if _, err = Load(); err == nil {
			t.Fatalf("%q must refuse startup", raw)
		}
	}
}

func TestParseReviewDueSoonWindow(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": DefaultReviewDueSoonWindow, " 12h ": 12 * time.Hour, "off": 0, "0": 0, "720h": 720 * time.Hour} {
		got, err := ParseReviewDueSoonWindow(raw)
		if err != nil || got != want {
			t.Errorf("%q = %v, %v, want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"soon", "-1h", "721h", "24"} {
		if _, err := ParseReviewDueSoonWindow(raw); err == nil {
			t.Errorf("%q must be refused", raw)
		}
	}
}

func TestParseReviewOverdueRepeatInterval(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": 0, "  ": 0, "1h": time.Hour, " 24h ": 24 * time.Hour, "720h": 720 * time.Hour, "90m": 90 * time.Minute} {
		got, err := ParseReviewOverdueRepeatInterval(raw)
		if err != nil || got != want {
			t.Errorf("%q = %v, %v, want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"0", "off", "59m", "-1h", "721h", "24", "soon", "0s"} {
		if _, err := ParseReviewOverdueRepeatInterval(raw); err == nil {
			t.Errorf("%q must refuse startup", raw)
		}
	}
}
