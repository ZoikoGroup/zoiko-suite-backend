package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

type Config struct {
	// EventResidencyRegion (EVENT_RESIDENCY_REGION) is the authoritative regional data-bearing context stamped on
	// every event (ZS-EVENT-001 section 4). Required.
	EventResidencyRegion     string
	Port                     string
	DatabaseURL              string
	KafkaBrokers             string
	KafkaEventsTopic         string
	AuthzServiceURL          string
	AuthzMTLSEnabled         bool
	AuthzMTLSURL             string
	MTLSManagementServiceURL string
	JurisdictionRulesURL     string
	// FilingTypes is the configured set of filing types (FILING_TYPES, comma
	// separated). Empty accepts any type: which returns an authority expects
	// is country configuration, not code.
	FilingTypes []string
	// Tier is the explicit, allow-listed kind of environment (ENVIRONMENT / ENV / APP_ENV); see ResolveTier.
	Tier Tier
	// Relay tunes the outbox relay (OUTBOX_RELAY_*).
	Relay RelaySettings
	// EventStrictPayload (EVENT_STRICT_PAYLOAD, directive A10): false (default) only reports a malformed legal event in the
	// log; true refuses to deliver it and quarantines its outbox row (reason MALFORMED_EVENT).
	EventStrictPayload bool
	// ContainmentReviewDueSoonEnabled (CONTAINMENT_REVIEW_DUE_SOON_ENABLED, default false) turns on the review-due-soon alert (F6).
	ContainmentReviewDueSoonEnabled bool
	// ContainmentReviewDueSoonWindow (CONTAINMENT_REVIEW_DUE_SOON_WINDOW, a Go duration): how far ahead of its review deadline an
	// ENGAGED switch is announced. The default (24h) is a PROPOSAL of this service, not a value approved by the legal owners.
	ContainmentReviewDueSoonWindow time.Duration
	// ContainmentReviewOverdueRepeatInterval (CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL, a Go duration, 1h to 30 days, Q7): how often
	// the review-overdue alert repeats while an ENGAGED switch stays past its deadline. Zero (unset, the default) announces each
	// switch once. There is no default value. A repeat never releases, restores or changes a switch.
	ContainmentReviewOverdueRepeatInterval time.Duration
}

func Load() (*Config, error) {
	tier, err := ResolveTier(os.Getenv)
	if err != nil {
		return nil, err
	}
	relay, err := RelaySettingsFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	strict, err := parseStrictFlag("EVENT_STRICT_PAYLOAD", os.Getenv("EVENT_STRICT_PAYLOAD"))
	if err != nil {
		return nil, err
	}
	dueSoon, err := parseStrictFlag("CONTAINMENT_REVIEW_DUE_SOON_ENABLED", os.Getenv("CONTAINMENT_REVIEW_DUE_SOON_ENABLED"))
	if err != nil {
		return nil, err
	}
	dueSoonWindow, err := ParseDueSoonWindow(os.Getenv("CONTAINMENT_REVIEW_DUE_SOON_WINDOW"))
	if err != nil {
		return nil, err
	}
	overdueRepeat, err := ParseOverdueRepeatInterval(os.Getenv("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL"))
	if err != nil {
		return nil, err
	}
	region := os.Getenv("EVENT_RESIDENCY_REGION")
	if region == "" {
		return nil, fmt.Errorf("EVENT_RESIDENCY_REGION is required")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8131"
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	return &Config{
		EventResidencyRegion:                   region,
		Port:                                   port,
		DatabaseURL:                            dbURL,
		KafkaBrokers:                           getEnvOrDefault("KAFKA_BROKERS", "kafka:9092"),
		KafkaEventsTopic:                       getEnvOrDefault("KAFKA_EVENTS_TOPIC", "zoiko.filing-tracker.events"),
		AuthzServiceURL:                        getEnvOrDefault("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		AuthzMTLSEnabled:                       getEnvOrDefault("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:                           getEnvOrDefault("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL:               getEnvOrDefault("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		JurisdictionRulesURL:                   getEnvOrDefault("JURISDICTION_RULES_URL", "http://jurisdiction-rules-svc:8081"),
		FilingTypes:                            splitList(os.Getenv("FILING_TYPES")),
		Tier:                                   tier,
		Relay:                                  relay,
		EventStrictPayload:                     strict,
		ContainmentReviewDueSoonEnabled:        dueSoon,
		ContainmentReviewDueSoonWindow:         dueSoonWindow,
		ContainmentReviewOverdueRepeatInterval: overdueRepeat,
	}, nil
}

func (c *Config) DSN() string {
	return c.DatabaseURL
}

func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func getEnvOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// parseStrictFlag reads a strict true/false flag: empty is false; anything but true or false refuses startup.
func parseStrictFlag(name, v string) (bool, error) {
	switch strings.TrimSpace(v) {
	case "":
		return false, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s must be true or false, got %q", name, v)
}

// DefaultDueSoonWindow is the PROPOSED default of CONTAINMENT_REVIEW_DUE_SOON_WINDOW. It is this service's proposal, not an
// approved value: the legal owners have not set a notice period.
const DefaultDueSoonWindow = 24 * time.Hour

// Bounds of the review-due-soon window: at least the sweep interval (a shorter window could be missed between two passes) and
// at most the longest switch lifetime (30 days).
const (
	minDueSoonWindow = time.Hour
	maxDueSoonWindow = 30 * 24 * time.Hour
)

// ParseDueSoonWindow reads CONTAINMENT_REVIEW_DUE_SOON_WINDOW: empty is DefaultDueSoonWindow; otherwise a Go duration within
// bounds, and anything else refuses startup.
func ParseDueSoonWindow(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return DefaultDueSoonWindow, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_DUE_SOON_WINDOW must be a duration such as 24h: %w", err)
	}
	if d < minDueSoonWindow || d > maxDueSoonWindow {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_DUE_SOON_WINDOW must be between %s and %s, got %s", minDueSoonWindow, maxDueSoonWindow, d)
	}
	return d, nil
}

// Bounds of CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL: at least the sweep interval, at most the longest switch lifetime.
const (
	minOverdueRepeat = time.Hour
	maxOverdueRepeat = 30 * 24 * time.Hour
)

// ParseOverdueRepeatInterval reads CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL (Q7). Empty means no repeat (zero): there is no
// default interval. Otherwise a Go duration from 1h to 30 days; anything else refuses startup.
func ParseOverdueRepeatInterval(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL must be a duration such as 24h: %w", err)
	}
	if d < minOverdueRepeat || d > maxOverdueRepeat {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL must be between %s and %s, got %s", minOverdueRepeat, maxOverdueRepeat, d)
	}
	return d, nil
}
