package config_test

import (
	"strings"
	"testing"
	"time"

	"zoiko.io/general-ledger-svc/internal/config"
)

func TestLoad_PeriodGateDefaults(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk") // required since the shared eventing outbox (main)
	t.Setenv("PERIOD_GATE_MODE", "")
	t.Setenv("PERIOD_GATE_SHADOW_TIMEOUT", "")
	t.Setenv("ACCOUNTING_PERIOD_URL", "")
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.PeriodGateMode != "off" || c.PeriodGateShadowTimeout != 300*time.Millisecond ||
		c.AccountingPeriodURL != "http://accounting-period-svc:8174" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestLoad_OffShadowEnforceAccepted(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk") // required since the shared eventing outbox (main)
	for m, want := range map[string]string{"off": "off", "OFF": "off", "shadow": "shadow", " Shadow ": "shadow", "enforce": "enforce", "ENFORCE": "enforce"} {
		t.Setenv("PERIOD_GATE_MODE", m)
		c, err := config.Load()
		if err != nil {
			t.Fatalf("%q: %v", m, err)
		}
		if c.PeriodGateMode != want {
			t.Fatalf("%q -> %q, want %q", m, c.PeriodGateMode, want)
		}
	}
}

// A typo must fail startup rather than run with no gate.
func TestLoad_GarbageModeRejectedAtStartup(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk") // required since the shared eventing outbox (main)
	for _, m := range []string{"on", "true", "shadow,enforce", "enforced", "garbage"} {
		t.Setenv("PERIOD_GATE_MODE", m)
		c, err := config.Load()
		if err == nil || c != nil {
			t.Fatalf("PERIOD_GATE_MODE=%q must fail startup, got cfg=%v err=%v", m, c, err)
		}
		if !strings.Contains(err.Error(), "allowed values are off, shadow or enforce") {
			t.Errorf("%q: error should list the allowed values, got: %v", m, err)
		}
	}
}

func TestLoad_EnforceTimeout(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("PERIOD_GATE_MODE", "enforce")
	t.Setenv("PERIOD_GATE_ENFORCE_TIMEOUT", "")
	c, err := config.Load()
	if err != nil || c.PeriodGateEnforceTimeout != 2*time.Second {
		t.Fatalf("default: %v %v", c, err)
	}
	for _, v := range []string{"abc", "0", "-1s", "2"} {
		t.Setenv("PERIOD_GATE_ENFORCE_TIMEOUT", v)
		if _, err := config.Load(); err == nil {
			t.Errorf("timeout %q should be rejected", v)
		}
	}
	t.Setenv("PERIOD_GATE_ENFORCE_TIMEOUT", "1500ms")
	if c, err := config.Load(); err != nil || c.PeriodGateEnforceTimeout != 1500*time.Millisecond {
		t.Fatalf("got %v %v", c, err)
	}
}

func TestLoad_BadShadowTimeoutRejected(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk") // required since the shared eventing outbox (main)
	for _, v := range []string{"abc", "0", "-5ms", "300"} {
		t.Setenv("PERIOD_GATE_MODE", "shadow")
		t.Setenv("PERIOD_GATE_SHADOW_TIMEOUT", v)
		if _, err := config.Load(); err == nil {
			t.Errorf("timeout %q should be rejected", v)
		}
	}
	t.Setenv("PERIOD_GATE_SHADOW_TIMEOUT", "750ms")
	c, err := config.Load()
	if err != nil || c.PeriodGateShadowTimeout != 750*time.Millisecond {
		t.Fatalf("got %v %v", c, err)
	}
}

func TestLoad_FXRateSourceMode(t *testing.T) {
	t.Setenv("EVENT_RESIDENCY_REGION", "uk")
	t.Setenv("FX_RATE_SOURCE_MODE", "")
	t.Setenv("FX_RATE_SHADOW_TIMEOUT", "")
	t.Setenv("TENANT_REGISTRY_URL", "")
	c, err := config.Load()
	if err != nil || c.FXRateSourceMode != "off" || c.FXRateShadowTimeout != 300*time.Millisecond ||
		c.TenantRegistryURL != "http://tenant-entity-registry-svc:8081" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	for raw, want := range map[string]string{" Shadow ": "shadow", "REGISTRY": "registry"} {
		t.Setenv("FX_RATE_SOURCE_MODE", raw)
		if c, err := config.Load(); err != nil || c.FXRateSourceMode != want {
			t.Fatalf("%q: %v %v", raw, c, err)
		}
	}
	// A typo is refused, never treated as off.
	for _, m := range []string{"enforce", "on", "registery", "garbage"} {
		t.Setenv("FX_RATE_SOURCE_MODE", m)
		if c, err := config.Load(); err == nil || c != nil {
			t.Fatalf("FX_RATE_SOURCE_MODE=%q must fail startup", m)
		}
	}
	t.Setenv("FX_RATE_SOURCE_MODE", "shadow")
	for _, v := range []string{"abc", "0", "-1ms", "300"} {
		t.Setenv("FX_RATE_SHADOW_TIMEOUT", v)
		if _, err := config.Load(); err == nil {
			t.Errorf("timeout %q should be rejected", v)
		}
	}
	t.Setenv("FX_RATE_SHADOW_TIMEOUT", "")
	for _, v := range []string{"abc", "0", "2"} {
		t.Setenv("FX_RATE_REGISTRY_TIMEOUT", v)
		if _, err := config.Load(); err == nil {
			t.Errorf("registry timeout %q should be rejected", v)
		}
	}
	t.Setenv("FX_RATE_REGISTRY_TIMEOUT", "")
	if c, err := config.Load(); err != nil || c.FXRateRegistryTimeout != 2*time.Second {
		t.Fatalf("registry timeout default: %v %v", c, err)
	}
}
