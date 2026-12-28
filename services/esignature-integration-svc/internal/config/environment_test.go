package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// clearTierVars unsets every variable ResolveTier reads, for the duration of the test.
func clearTierVars(t *testing.T) {
	t.Helper()
	for _, k := range envVars {
		t.Setenv(k, "")
	}
}

// The service refuses to start (Config.Validate is what main calls) when the environment is missing or not on the
// allow-list, and nothing is assumed to be a developer environment.
func TestValidateRefusesMissingOrInvalidEnvironment(t *testing.T) {
	for name, set := range map[string]map[string]string{
		"missing":  {},
		"blank":    {"ENVIRONMENT": "   "},
		"typo":     {"ENVIRONMENT": "prodution"},
		"unknown":  {"ENVIRONMENT": "qa"},
		"conflict": {"ENVIRONMENT": "dev", "ENV": "production"},
	} {
		t.Run(name, func(t *testing.T) {
			clearTierVars(t)
			for k, v := range set {
				t.Setenv(k, v)
			}
			if err := Load().Validate(); err == nil {
				t.Fatalf("Validate accepted environment %v; the service must not start", set)
			}
		})
	}
}

func TestValidateAcceptsAllowListedEnvironment(t *testing.T) {
	clearTierVars(t)
	t.Setenv("ENVIRONMENT", "dev")
	if err := Load().Validate(); err != nil {
		t.Fatalf("dev must start: %v", err)
	}
}

// A protected tier with a plain-HTTP contract-lifecycle link is refused (the existing link rule, via Validate).
func TestValidateProtectedRefusesPlainContractLink(t *testing.T) {
	clearTierVars(t)
	t.Setenv("ENVIRONMENT", "production")
	t.Setenv("CONTRACT_LIFECYCLE_URL", "http://contract-lifecycle-svc:8140")
	if err := Load().Validate(); err == nil {
		t.Fatal("a plain HTTP internal link must be refused in production")
	}
}

// The deployed manifest must name the environment explicitly, with a value the service accepts: a manifest that omits
// it, or sets a value the allow-list rejects, would crash-loop (or, worse, be "fixed" by someone loosening the check).
func TestKubernetesManifestSetsAnAllowListedEnvironment(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "deployments", "kubernetes", "manifests", "37-app-esignature-integration.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("manifest not present in this checkout: %v", err)
	}
	m := regexp.MustCompile(`(?m)^\s*-\s*name:\s*(ENVIRONMENT|ENV|APP_ENV)\s*\r?\n\s*value:\s*"([^"]*)"`).FindAllStringSubmatch(string(raw), -1)
	if len(m) == 0 {
		t.Fatal("the esignature manifest sets none of ENVIRONMENT / ENV / APP_ENV: the service would refuse to start")
	}
	get := map[string]string{}
	for _, g := range m {
		get[g[1]] = g[2]
	}
	if _, err := ResolveTier(func(k string) string { return get[k] }); err != nil {
		t.Fatalf("the manifest's environment is refused by the service: %v", err)
	}
}

func TestOutboxSettingsDefaultSafelyAndRejectBadValues(t *testing.T) {
	for _, k := range []string{"OUTBOX_POLL_INTERVAL", "OUTBOX_BATCH_SIZE", "OUTBOX_BASE_BACKOFF", "OUTBOX_MAX_BACKOFF"} {
		t.Setenv(k, "")
	}
	c := Load()
	if c.OutboxPollInterval != 1500*time.Millisecond || c.OutboxBatchSize != 50 || c.OutboxBaseBackoff != 2*time.Second || c.OutboxMaxBackoff != 5*time.Minute {
		t.Fatalf("defaults wrong: %+v", c)
	}
	t.Setenv("OUTBOX_POLL_INTERVAL", "250ms")
	t.Setenv("OUTBOX_BATCH_SIZE", "10")
	t.Setenv("OUTBOX_BASE_BACKOFF", "-1s")
	t.Setenv("OUTBOX_MAX_BACKOFF", "banana")
	c = Load()
	if c.OutboxPollInterval != 250*time.Millisecond || c.OutboxBatchSize != 10 {
		t.Fatalf("valid overrides ignored: %+v", c)
	}
	if c.OutboxBaseBackoff != 2*time.Second || c.OutboxMaxBackoff != 5*time.Minute {
		t.Fatalf("invalid values must fall back to the defaults: %+v", c)
	}
}

func TestEventStrictPayloadDefaultsOffAndIsParsedStrictly(t *testing.T) {
	t.Setenv("EVENT_STRICT_PAYLOAD", "")
	if Load().EventStrictPayload {
		t.Fatal("must default to false")
	}
	t.Setenv("EVENT_STRICT_PAYLOAD", "true")
	if !Load().EventStrictPayload {
		t.Fatal("true not read")
	}
	t.Setenv("EVENT_STRICT_PAYLOAD", "yes")
	if err := Load().Validate(); err == nil || !strings.Contains(err.Error(), "EVENT_STRICT_PAYLOAD") {
		t.Fatal("a value other than true/false must be refused")
	}
}
