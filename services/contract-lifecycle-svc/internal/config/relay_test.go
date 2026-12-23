package config

import (
	"strings"
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// The defaults must equal the relay's own, so an unset environment behaves exactly as it did before P6.
func TestRelayDefaultsMatchTheRelay(t *testing.T) {
	d := DefaultRelaySettings()
	if d.BaseBackoff != outbox.DefaultBaseBackoff || d.MaxBackoff != outbox.DefaultMaxBackoff || d.Lease != outbox.DefaultLease ||
		d.PublishTimeout != outbox.DefaultPublishTimeout || d.TripAfter != outbox.DefaultTripAfter ||
		d.Interval != 1500*time.Millisecond || d.BatchSize != 50 {
		t.Fatalf("relay defaults drifted: %+v", d)
	}
	got, err := RelaySettingsFromEnv(envOf(nil))
	if err != nil || got != d {
		t.Fatalf("unset env: %+v %v", got, err)
	}
}

func TestRelaySettingsFromEnv(t *testing.T) {
	got, err := RelaySettingsFromEnv(envOf(map[string]string{"OUTBOX_RELAY_BATCH_SIZE": "200", "OUTBOX_RELAY_INTERVAL": "500ms",
		"OUTBOX_RELAY_BACKOFF_BASE": "1s", "OUTBOX_RELAY_BACKOFF_MAX": "1m", "OUTBOX_RELAY_TRIP_AFTER": "5", "OUTBOX_RELAY_LEASE": "5m", "OUTBOX_RELAY_PUBLISH_TIMEOUT": "20s"}))
	if err != nil || got.BatchSize != 200 || got.Interval != 500*time.Millisecond || got.TripAfter != 5 || got.Lease != 5*time.Minute {
		t.Fatalf("%+v %v", got, err)
	}
	for name, env := range map[string]map[string]string{
		"batch zero":          {"OUTBOX_RELAY_BATCH_SIZE": "0"},
		"batch not a number":  {"OUTBOX_RELAY_BATCH_SIZE": "lots"},
		"interval too small":  {"OUTBOX_RELAY_INTERVAL": "1ms"},
		"max below base":      {"OUTBOX_RELAY_BACKOFF_BASE": "1m", "OUTBOX_RELAY_BACKOFF_MAX": "1s"},
		"lease below batches": {"OUTBOX_RELAY_LEASE": "10s", "OUTBOX_RELAY_PUBLISH_TIMEOUT": "10s"},
	} {
		if _, err := RelaySettingsFromEnv(envOf(env)); err == nil {
			t.Errorf("%s must be refused, not replaced by a default", name)
		}
	}
}

// A bad relay setting stops startup through Load.
func TestLoadRefusesABadRelaySetting(t *testing.T) {
	if _, err := load(t, map[string]string{"ENVIRONMENT": "dev", "OUTBOX_RELAY_BATCH_SIZE": "-1"}); err == nil || !strings.Contains(err.Error(), "OUTBOX_RELAY_BATCH_SIZE") {
		t.Fatalf("%v", err)
	}
	cfg, err := load(t, map[string]string{"ENVIRONMENT": "dev", "OUTBOX_RELAY_BATCH_SIZE": "77"})
	if err != nil || cfg.Relay.BatchSize != 77 {
		t.Fatalf("%+v %v", cfg, err)
	}
}
