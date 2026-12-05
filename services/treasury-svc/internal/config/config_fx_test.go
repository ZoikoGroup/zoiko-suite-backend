package config

import (
	"testing"
	"time"
)

func TestLoad_FXRateSource(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	for _, k := range []string{"FX_RATE_SOURCE_MODE", "FX_RATE_MAX_AGE_DAYS", "FX_RATE_REGISTRY_TIMEOUT", "TENANT_REGISTRY_URL", "TENANT_REGISTRY_MTLS_URL"} {
		t.Setenv(k, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.FXRateSourceMode != "off" || c.FXRateMaxAgeDays != 31 || c.FXRateRegistryTimeout != 2*time.Second ||
		c.TenantRegistryURL != "http://tenant-entity-registry-svc:8081" || c.TenantRegistryMTLSURL != "" {
		t.Fatalf("defaults: %+v", c)
	}

	t.Setenv("FX_RATE_SOURCE_MODE", " Registry ")
	t.Setenv("FX_RATE_MAX_AGE_DAYS", "0")
	if c, err := Load(); err != nil || c.FXRateSourceMode != "registry" || c.FXRateMaxAgeDays != 0 {
		t.Fatalf("registry: %+v %v", c, err)
	}

	// A typo or a bad bound fails startup; it never quietly runs on treasury's own rates.
	for k, bad := range map[string][]string{
		"FX_RATE_SOURCE_MODE":      {"shadow", "on", "registery"},
		"FX_RATE_MAX_AGE_DAYS":     {"-1", "367", "x"},
		"FX_RATE_REGISTRY_TIMEOUT": {"0", "2", "abc"},
	} {
		for _, v := range bad {
			t.Setenv("FX_RATE_SOURCE_MODE", "registry")
			t.Setenv("FX_RATE_MAX_AGE_DAYS", "")
			t.Setenv("FX_RATE_REGISTRY_TIMEOUT", "")
			t.Setenv(k, v)
			if _, err := Load(); err == nil {
				t.Errorf("%s=%q must fail startup", k, v)
			}
		}
	}
}
