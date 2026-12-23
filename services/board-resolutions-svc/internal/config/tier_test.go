package config

import (
	"strings"
	"testing"
)

// load sets the minimum a service needs plus the extras, clearing every environment name first.
func load(t *testing.T, extra map[string]string) (*Config, error) {
	t.Helper()
	for _, k := range []string{"ENVIRONMENT", "ENV", "APP_ENV", "CORPORATE_ACTIONS_URL", "AUTHZ_SERVICE_URL", "EVIDENCE_REQ_URL",
		"REQUIRE_REGISTER_REFERENCED_ENTITLEMENT", "REQUIRE_EXPECTED_VERSION"} {
		t.Setenv(k, "")
	}
	t.Setenv("EVENT_RESIDENCY_REGION", "eu")
	t.Setenv("DATABASE_URL", "postgres://x/test")
	for k, v := range extra {
		t.Setenv(k, v)
	}
	return Load()
}

func TestLoadRefusesAnUnsetOrUnknownEnvironment(t *testing.T) {
	if _, err := load(t, nil); err == nil || !strings.Contains(err.Error(), "environment is not set") {
		t.Fatalf("unset: %v", err)
	}
	for _, bad := range []string{"prodution", "Production2", "live", "local1", "true"} {
		if _, err := load(t, map[string]string{"ENV": bad}); err == nil || !strings.Contains(err.Error(), "not a recognised environment") {
			t.Fatalf("%q must stop startup: %v", bad, err)
		}
	}
	// a blank value is "not set", never "local"
	if _, err := load(t, map[string]string{"ENV": "   "}); err == nil {
		t.Fatal("a blank environment must stop startup")
	}
}

func TestLoadAcceptsEachAllowListedEnvironmentAndNamesItsTier(t *testing.T) {
	for name, tier := range map[string]Tier{"local": TierDeveloper, "dev": TierDeveloper, "development": TierDeveloper, "test": TierDeveloper, "LOCAL": TierDeveloper} {
		cfg, err := load(t, map[string]string{"ENV": name})
		if err != nil || cfg.Tier != tier {
			t.Fatalf("%s: %+v %v", name, cfg, err)
		}
	}
	for _, name := range []string{"staging", "stage", "production", "prod"} {
		cfg, err := load(t, map[string]string{"ENVIRONMENT": name, "AUTHZ_SERVICE_URL": "https://authorization-svc:8449",
			"EVIDENCE_REQ_URL": "https://evidence-requirements-svc:8130", "DATABASE_URL": "postgres://x/test?sslmode=require"})
		if err != nil || cfg.Tier != TierProtected {
			t.Fatalf("%s: %+v %v", name, cfg, err)
		}
	}
}

func TestLoadRefusesDisagreeingEnvironmentNames(t *testing.T) {
	if _, err := load(t, map[string]string{"ENVIRONMENT": "production", "ENV": "local"}); err == nil || !strings.Contains(err.Error(), "different kinds") {
		t.Fatalf("%v", err)
	}
}

func TestProtectedTierKeepsTheProductionChecks(t *testing.T) {
	// sslmode=disable and a localhost authorization link are refused in staging as well as production (the old check
	// only looked for the exact string "production").
	for _, env := range []string{"staging", "prod"} {
		_, err := load(t, map[string]string{"ENV": env, "DATABASE_URL": "postgres://x/test?sslmode=disable", "AUTHZ_SERVICE_URL": "http://localhost:8089"})
		if err == nil || !strings.Contains(err.Error(), "sslmode=disable") || !strings.Contains(err.Error(), "AUTHZ_SERVICE_URL") {
			t.Fatalf("%s: %v", env, err)
		}
	}
	// a developer environment is not subject to them
	if _, err := load(t, map[string]string{"ENV": "dev", "DATABASE_URL": "postgres://x/test?sslmode=disable"}); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterReferencedEntitlementFlag(t *testing.T) {
	cfg, err := load(t, map[string]string{"ENV": "dev"})
	if err != nil || cfg.RequireRegisterReferencedEntitlement {
		t.Fatalf("default must be off: %+v %v", cfg, err)
	}
	cfg, err = load(t, map[string]string{"ENV": "dev", "REQUIRE_REGISTER_REFERENCED_ENTITLEMENT": "true"})
	if err != nil || !cfg.RequireRegisterReferencedEntitlement {
		t.Fatalf("%+v %v", cfg, err)
	}
	for _, bad := range []string{"True", "1", "yes", "ture"} {
		if _, err := load(t, map[string]string{"ENV": "dev", "REQUIRE_REGISTER_REFERENCED_ENTITLEMENT": bad}); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}
