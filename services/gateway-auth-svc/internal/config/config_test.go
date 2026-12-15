package config

import (
	"strings"
	"testing"
	"time"
)

// Enabling mTLS for a peer must change the URL the gateway calls. The 25 Sep
// wiring read the *_MTLS_URL values and never used them, so the mTLS client
// was handed the plain http:// URL and "enabled" sent plaintext.
func TestLoad_MTLSEnabledSwitchesPeerURLs(t *testing.T) {
	t.Setenv("IDENTITY_JWKS_URL", "http://identity-svc:8080/.well-known/jwks.json")
	t.Setenv("TENANT_REGISTRY_URL", "http://tenant-entity-registry-svc:8081")
	t.Setenv("IDENTITY_JWKS_MTLS_ENABLED", "true")
	t.Setenv("IDENTITY_JWKS_MTLS_URL", "https://identity-svc:8449/.well-known/jwks.json")
	t.Setenv("TENANT_REGISTRY_MTLS_ENABLED", "true")
	t.Setenv("TENANT_REGISTRY_MTLS_URL", "https://tenant-entity-registry-svc:8449")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.JWKSURL != "https://identity-svc:8449/.well-known/jwks.json" {
		t.Errorf("JWKS still called at %q with mTLS enabled", cfg.JWKSURL)
	}
	if cfg.TenantRegistryURL != "https://tenant-entity-registry-svc:8449" {
		t.Errorf("tenant registry still called at %q with mTLS enabled", cfg.TenantRegistryURL)
	}
}

// An mTLS URL that is not https:// would be sent as plaintext. Refuse to boot.
func TestLoad_MTLSEnabledRefusesPlaintextURL(t *testing.T) {
	for _, tc := range []struct{ enable, url string }{
		{"IDENTITY_JWKS_MTLS_ENABLED", "IDENTITY_JWKS_MTLS_URL"},
		{"TENANT_REGISTRY_MTLS_ENABLED", "TENANT_REGISTRY_MTLS_URL"},
	} {
		t.Run(tc.enable, func(t *testing.T) {
			t.Setenv(tc.enable, "true")
			t.Setenv(tc.url, "http://peer:8080")
			if _, err := Load(); err == nil {
				t.Fatalf("%s=true with an http:// URL must fail Load", tc.enable)
			}
		})
	}
}

// Disabled (the default) leaves the plain URLs alone.
func TestLoad_MTLSDisabledKeepsPlainURLs(t *testing.T) {
	t.Setenv("IDENTITY_JWKS_URL", "http://identity-svc:8080/.well-known/jwks.json")
	t.Setenv("TENANT_REGISTRY_URL", "http://tenant-entity-registry-svc:8081")
	t.Setenv("IDENTITY_JWKS_MTLS_ENABLED", "")
	t.Setenv("TENANT_REGISTRY_MTLS_ENABLED", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.JWKSURL != "http://identity-svc:8080/.well-known/jwks.json" || cfg.TenantRegistryURL != "http://tenant-entity-registry-svc:8081" {
		t.Errorf("mTLS off must not rewrite URLs: jwks=%q registry=%q", cfg.JWKSURL, cfg.TenantRegistryURL)
	}
}

// CARTA_RESOURCE_SENSITIVITY takes carta-svc's own vocabulary. The docs used
// to list CRITICAL, which carta-svc does not know and scored as no
// sensitivity at all; it is now refused at start instead of silently weakened.
func TestLoad_CartaSensitivityMustBeCartasVocabulary(t *testing.T) {
	for _, v := range []string{"LOW", "MEDIUM", "high", " RESTRICTED "} {
		t.Setenv("CARTA_RESOURCE_SENSITIVITY", v)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("%q refused: %v", v, err)
		}
		if cfg.CartaResourceSensitivity != strings.ToUpper(strings.TrimSpace(v)) {
			t.Fatalf("%q normalised to %q", v, cfg.CartaResourceSensitivity)
		}
	}
	for _, v := range []string{"CRITICAL", "SECRET", ""} {
		t.Setenv("CARTA_RESOURCE_SENSITIVITY", v)
		if v == "" {
			// unset falls back to the MEDIUM default; an explicit blank is refused
			t.Setenv("CARTA_RESOURCE_SENSITIVITY", " ")
		}
		if _, err := Load(); err == nil {
			t.Fatalf("%q must be refused", v)
		}
	}
}

func TestLoad_DependencyBreakerDefaultsAndOverrides(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DependencyBreakerFailures != 3 || cfg.DependencyBreakerCooldown != 30*time.Second {
		t.Fatalf("defaults %d / %v, want 3 / 30s", cfg.DependencyBreakerFailures, cfg.DependencyBreakerCooldown)
	}
	t.Setenv("GATEWAY_DEPENDENCY_BREAKER_FAILURES", "5")
	t.Setenv("GATEWAY_DEPENDENCY_BREAKER_COOLDOWN_SECONDS", "60")
	if cfg, err = Load(); err != nil || cfg.DependencyBreakerFailures != 5 || cfg.DependencyBreakerCooldown != time.Minute {
		t.Fatalf("overrides not applied: %+v %v", cfg, err)
	}
	t.Setenv("GATEWAY_DEPENDENCY_BREAKER_FAILURES", "0")
	if _, err := Load(); err == nil {
		t.Fatal("a zero threshold must be refused")
	}
}
