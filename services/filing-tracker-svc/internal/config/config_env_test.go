package config

import (
	"strings"
	"testing"
	"time"

	"zoiko.io/filing-tracker-svc/internal/outbox"
)

func load(t *testing.T, extra map[string]string) (*Config, error) {
	t.Helper()
	for _, k := range []string{"ENVIRONMENT", "ENV", "APP_ENV", "OUTBOX_RELAY_INTERVAL", "OUTBOX_RELAY_BATCH_SIZE", "OUTBOX_RELAY_BACKOFF_BASE",
		"OUTBOX_RELAY_BACKOFF_MAX", "OUTBOX_RELAY_LEASE", "OUTBOX_RELAY_PUBLISH_TIMEOUT", "OUTBOX_RELAY_TRIP_AFTER"} {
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
	for _, bad := range []string{"prodution", "Production!", "live", "  "} {
		if _, err := load(t, map[string]string{"ENVIRONMENT": bad}); err == nil {
			t.Errorf("%q must stop startup", bad)
		}
	}
	if _, err := load(t, map[string]string{"ENVIRONMENT": "production", "APP_ENV": "dev"}); err == nil || !strings.Contains(err.Error(), "different kinds") {
		t.Fatalf("disagreeing names: %v", err)
	}
}

func TestLoadAcceptsTheAllowList(t *testing.T) {
	for env, want := range map[string]Tier{"local": TierDeveloper, "DEV": TierDeveloper, "test": TierDeveloper, "staging": TierProtected, "prod": TierProtected, "production": TierProtected} {
		cfg, err := load(t, map[string]string{"ENVIRONMENT": env})
		if err != nil || cfg.Tier != want {
			t.Errorf("%s: %+v %v", env, cfg, err)
		}
	}
	if cfg, err := load(t, map[string]string{"ENV": "stage"}); err != nil || cfg.Tier != TierProtected {
		t.Errorf("ENV alias: %+v %v", cfg, err)
	}
}

func TestRelaySettingsDefaultsEqualTheRelaysOwn(t *testing.T) {
	d := DefaultRelaySettings()
	if d.BaseBackoff != outbox.DefaultBaseBackoff || d.MaxBackoff != outbox.DefaultMaxBackoff || d.Lease != outbox.DefaultLease ||
		d.PublishTimeout != outbox.DefaultPublishTimeout || d.TripAfter != outbox.DefaultTripAfter {
		t.Fatalf("defaults drifted from the relay: %+v", d)
	}
	cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev"})
	if err != nil || cfg.Relay != d {
		t.Fatalf("unset env must give the defaults: %+v %v", cfg, err)
	}
}

func TestRelaySettingsFromEnv(t *testing.T) {
	cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev", "OUTBOX_RELAY_INTERVAL": "500ms", "OUTBOX_RELAY_BATCH_SIZE": "10",
		"OUTBOX_RELAY_BACKOFF_BASE": "1s", "OUTBOX_RELAY_BACKOFF_MAX": "1m", "OUTBOX_RELAY_LEASE": "90s", "OUTBOX_RELAY_PUBLISH_TIMEOUT": "5s", "OUTBOX_RELAY_TRIP_AFTER": "5"})
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Relay
	if r.Interval != 500*time.Millisecond || r.BatchSize != 10 || r.BaseBackoff != time.Second || r.MaxBackoff != time.Minute || r.Lease != 90*time.Second || r.PublishTimeout != 5*time.Second || r.TripAfter != 5 {
		t.Fatalf("%+v", r)
	}
	for name, env := range map[string]map[string]string{
		"not a duration":      {"OUTBOX_RELAY_INTERVAL": "soon"},
		"batch too large":     {"OUTBOX_RELAY_BATCH_SIZE": "5000"},
		"zero trip":           {"OUTBOX_RELAY_TRIP_AFTER": "0"},
		"max below base":      {"OUTBOX_RELAY_BACKOFF_BASE": "10s", "OUTBOX_RELAY_BACKOFF_MAX": "5s"},
		"lease too short":     {"OUTBOX_RELAY_LEASE": "20s", "OUTBOX_RELAY_PUBLISH_TIMEOUT": "10s", "OUTBOX_RELAY_TRIP_AFTER": "3"},
		"timeout out of range": {"OUTBOX_RELAY_PUBLISH_TIMEOUT": "1h"},
	} {
		env["ENVIRONMENT"] = "dev"
		if _, err := load(t, env); err == nil {
			t.Errorf("%s: an invalid relay setting must stop startup", name)
		}
	}
}
