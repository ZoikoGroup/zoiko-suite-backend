package config_test

import (
	"strings"
	"testing"

	"zoiko.io/authorization-svc/internal/config"
)

// §16 reason_code is enforced unless a deployment explicitly opts back to
// warn: a manifest that never mentions AUTHZ_COMMAND_CONTRACT must not
// silently admit reasonless destructive commands.
func TestCommandContract_DefaultsToEnforce(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{{"", true}, {"enforce", true}, {"ENFORCE", true}, {"warn", false}, {"WARN", false}} {
		t.Setenv("AUTHZ_COMMAND_CONTRACT", tc.value)
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.CommandContractEnforce != tc.want {
			t.Errorf("AUTHZ_COMMAND_CONTRACT=%q: enforce = %v, want %v", tc.value, cfg.CommandContractEnforce, tc.want)
		}
	}
}

func TestEntityRegistryURL_FromEnv(t *testing.T) {
	t.Setenv("AUTHZ_ENTITY_REGISTRY_URL", "http://tenant-entity-registry-svc:8081")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EntityRegistryURL != "http://tenant-entity-registry-svc:8081" {
		t.Errorf("EntityRegistryURL = %q", cfg.EntityRegistryURL)
	}
}

func TestEntityRegistryMTLSURL_NeedsABootstrapToken(t *testing.T) {
	t.Setenv("AUTHZ_ENTITY_REGISTRY_URL", "http://tenant-entity-registry-svc:8081")
	t.Setenv("AUTHZ_ENTITY_REGISTRY_MTLS_URL", "https://tenant-entity-registry-svc:8449")
	t.Setenv("MTLS_BOOTSTRAP_TOKEN_PATH", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Validate has other requirements too (JWKS URL, …); only the registry's
	// own refusal is asserted here.
	const refusal = "AUTHZ_ENTITY_REGISTRY_MTLS_URL needs MTLS_BOOTSTRAP_TOKEN_PATH"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("without a bootstrap token: Validate() = %v, want %q", err, refusal)
	}
	t.Setenv("MTLS_BOOTSTRAP_TOKEN_PATH", "/bootstrap/token")
	cfg, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil && strings.Contains(err.Error(), refusal) {
		t.Fatalf("with a bootstrap token: %v", err)
	}
	if cfg.EntityRegistryMTLSURL != "https://tenant-entity-registry-svc:8449" {
		t.Errorf("EntityRegistryMTLSURL = %q", cfg.EntityRegistryMTLSURL)
	}
}
