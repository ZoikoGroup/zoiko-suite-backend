package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RelaySettings tunes the transactional outbox relay (ZS-LEG-DEC-055 P6). The defaults equal the relay's own, so an
// unset environment behaves exactly as before. A value that is set but invalid stops startup; it is never replaced.
type RelaySettings struct {
	Interval       time.Duration // OUTBOX_RELAY_INTERVAL, 100ms..1m
	BatchSize      int           // OUTBOX_RELAY_BATCH_SIZE, 1..1000
	BaseBackoff    time.Duration // OUTBOX_RELAY_BACKOFF_BASE, 100ms..10m
	MaxBackoff     time.Duration // OUTBOX_RELAY_BACKOFF_MAX, base..24h
	Lease          time.Duration // OUTBOX_RELAY_LEASE, 10s..1h, and above TripAfter x PublishTimeout
	PublishTimeout time.Duration // OUTBOX_RELAY_PUBLISH_TIMEOUT, 1s..2m
	TripAfter      int           // OUTBOX_RELAY_TRIP_AFTER, 1..100
}

// DefaultRelaySettings mirror the relay's defaults (asserted by a test against internal/outbox).
func DefaultRelaySettings() RelaySettings {
	return RelaySettings{Interval: 1500 * time.Millisecond, BatchSize: 50, BaseBackoff: 2 * time.Second, MaxBackoff: 5 * time.Minute,
		Lease: 2 * time.Minute, PublishTimeout: 10 * time.Second, TripAfter: 3}
}

func durEnv(get func(string) string, key string, min, max time.Duration, into *time.Duration) error {
	v := strings.TrimSpace(get(key))
	if v == "" {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < min || d > max {
		return fmt.Errorf("%s must be a duration from %s to %s, got %q", key, min, max, v)
	}
	*into = d
	return nil
}

func intEnv(get func(string) string, key string, min, max int, into *int) error {
	v := strings.TrimSpace(get(key))
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		return fmt.Errorf("%s must be an integer from %d to %d, got %q", key, min, max, v)
	}
	*into = n
	return nil
}

// RelaySettingsFromEnv reads the relay settings through get.
func RelaySettingsFromEnv(get func(string) string) (RelaySettings, error) {
	c := DefaultRelaySettings()
	for _, step := range []func() error{
		func() error { return durEnv(get, "OUTBOX_RELAY_INTERVAL", 100*time.Millisecond, time.Minute, &c.Interval) },
		func() error { return intEnv(get, "OUTBOX_RELAY_BATCH_SIZE", 1, 1000, &c.BatchSize) },
		func() error { return durEnv(get, "OUTBOX_RELAY_BACKOFF_BASE", 100*time.Millisecond, 10*time.Minute, &c.BaseBackoff) },
		func() error { return durEnv(get, "OUTBOX_RELAY_BACKOFF_MAX", 100*time.Millisecond, 24*time.Hour, &c.MaxBackoff) },
		func() error { return durEnv(get, "OUTBOX_RELAY_LEASE", 10*time.Second, time.Hour, &c.Lease) },
		func() error { return durEnv(get, "OUTBOX_RELAY_PUBLISH_TIMEOUT", time.Second, 2*time.Minute, &c.PublishTimeout) },
		func() error { return intEnv(get, "OUTBOX_RELAY_TRIP_AFTER", 1, 100, &c.TripAfter) },
	} {
		if err := step(); err != nil {
			return c, err
		}
	}
	if c.MaxBackoff < c.BaseBackoff {
		return c, fmt.Errorf("OUTBOX_RELAY_BACKOFF_MAX (%s) cannot be below OUTBOX_RELAY_BACKOFF_BASE (%s)", c.MaxBackoff, c.BaseBackoff)
	}
	if c.Lease <= time.Duration(c.TripAfter)*c.PublishTimeout {
		return c, fmt.Errorf("OUTBOX_RELAY_LEASE (%s) must exceed OUTBOX_RELAY_TRIP_AFTER x OUTBOX_RELAY_PUBLISH_TIMEOUT (%s): a claim would expire while its batch is still publishing", c.Lease, time.Duration(c.TripAfter)*c.PublishTimeout)
	}
	return c, nil
}
