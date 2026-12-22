package config

import (
	"strings"
	"testing"
)

// load sets the minimum a service needs and the given extras, then reads the configuration.
func load(t *testing.T, extra map[string]string) (*Config, error) {
	t.Helper()
	for _, k := range []string{"ENVIRONMENT", "ENV", "APP_ENV", "ESIGNATURE_SERVICE_URL", "GOVERNANCE_LOG_URL", "GOVERNANCE_LOG_MTLS_URL", "ALLOW_INTERNAL_PLAINTEXT"} {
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
	if _, err := load(t, map[string]string{"ENVIRONMENT": "prodution"}); err == nil {
		t.Fatal("a typo must stop startup")
	}
}

func TestLoadInADeveloperEnvironmentNeedsNoLinksSet(t *testing.T) {
	cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev"})
	if err != nil || cfg.Tier != TierDeveloper {
		t.Fatalf("%+v %v", cfg, err)
	}
}

func TestLoadProtectedCoversTheGovernanceLog(t *testing.T) {
	secure := map[string]string{"ENVIRONMENT": "production", "ESIGNATURE_SERVICE_URL": "https://esignature-integration-svc:8452"}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range secure {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	// Neither governance variable set: the plain built-in default must not be used in production.
	if _, err := load(t, secure); err == nil || !strings.Contains(err.Error(), "GOVERNANCE_LOG_URL is not set") {
		t.Fatalf("a missing governance log link: %v", err)
	}
	if _, err := load(t, with(map[string]string{"GOVERNANCE_LOG_URL": "http://governance-svc:8083"})); err == nil || !strings.Contains(err.Error(), "GOVERNANCE_LOG_URL is not https") {
		t.Fatalf("a plain governance log link: %v", err)
	}
	// The mTLS URL is the link that is used when set, so it is the one that is checked.
	if _, err := load(t, with(map[string]string{"GOVERNANCE_LOG_MTLS_URL": "http://governance-svc:8453"})); err == nil || !strings.Contains(err.Error(), "GOVERNANCE_LOG_MTLS_URL is not https") {
		t.Fatalf("a plain mTLS-named link: %v", err)
	}
	if cfg, err := load(t, with(map[string]string{"GOVERNANCE_LOG_MTLS_URL": "https://governance-svc:8453"})); err != nil || cfg.Tier != TierProtected {
		t.Fatalf("a configured secure link: %+v %v", cfg, err)
	}
	if _, err := load(t, with(map[string]string{"GOVERNANCE_LOG_URL": "https://governance-svc:8453", "ALLOW_INTERNAL_PLAINTEXT": "true"})); err == nil {
		t.Fatal("the retired override must stop a protected startup")
	}
}
