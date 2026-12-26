package config

import (
	"strings"
	"testing"
)

func resolve(env map[string]string) (Tier, error) {
	return ResolveTier(func(k string) string { return env[k] })
}

func TestResolveTierRefusesUnsetBlankAndUnknown(t *testing.T) {
	if _, err := resolve(nil); err == nil || !strings.Contains(err.Error(), "environment is not set") {
		t.Fatalf("unset: %v", err)
	}
	if _, err := resolve(map[string]string{"ENVIRONMENT": "   "}); err == nil {
		t.Fatal("a blank environment must stop startup")
	}
	for _, bad := range []string{"prodution", "Production2", "live", "local1", "true"} {
		for _, k := range []string{"ENVIRONMENT", "ENV", "APP_ENV"} {
			if _, err := resolve(map[string]string{k: bad}); err == nil || !strings.Contains(err.Error(), "not a recognised environment") {
				t.Fatalf("%s=%q must stop startup: %v", k, bad, err)
			}
		}
	}
}

func TestResolveTierAllowList(t *testing.T) {
	for _, n := range []string{"local", "dev", "development", "test", "LOCAL", " Dev "} {
		if tier, err := resolve(map[string]string{"ENVIRONMENT": n}); err != nil || tier != TierDeveloper {
			t.Fatalf("%q: %v %v", n, tier, err)
		}
	}
	for _, n := range []string{"staging", "stage", "production", "prod"} {
		if tier, err := resolve(map[string]string{"ENVIRONMENT": n}); err != nil || tier != TierProtected {
			t.Fatalf("%q: %v %v", n, tier, err)
		}
	}
}

func TestResolveTierRefusesDisagreeingNames(t *testing.T) {
	if _, err := resolve(map[string]string{"ENVIRONMENT": "production", "ENV": "local"}); err == nil || !strings.Contains(err.Error(), "different kinds") {
		t.Fatalf("%v", err)
	}
}

func TestLoadRefusesAnUnsetOrUnknownEnvironment(t *testing.T) {
	for _, k := range []string{"ENVIRONMENT", "ENV", "APP_ENV"} {
		t.Setenv(k, "")
	}
	t.Setenv("EVENT_RESIDENCY_REGION", "eu")
	t.Setenv("DATABASE_URL", "postgres://x/test")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "environment is not set") {
		t.Fatalf("unset must refuse startup: %v", err)
	}
	t.Setenv("ENVIRONMENT", "prodution")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "not a recognised environment") {
		t.Fatalf("typo must refuse startup: %v", err)
	}
	t.Setenv("ENVIRONMENT", "dev")
	if cfg, err := Load(); err != nil || cfg.Tier != TierDeveloper {
		t.Fatalf("dev: %+v %v", cfg, err)
	}
}

func TestLocalEnvFollowsTheTier(t *testing.T) {
	if !(&Config{Tier: TierDeveloper}).LocalEnv() || (&Config{Tier: TierProtected}).LocalEnv() || (&Config{}).LocalEnv() {
		t.Fatal("only the developer tier is local")
	}
}
