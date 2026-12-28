package config

import (
	"fmt"
	"os"
	"strings"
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
		EventResidencyRegion:     region,
		Port:                     port,
		DatabaseURL:              dbURL,
		KafkaBrokers:             getEnvOrDefault("KAFKA_BROKERS", "kafka:9092"),
		KafkaEventsTopic:         getEnvOrDefault("KAFKA_EVENTS_TOPIC", "zoiko.filing-tracker.events"),
		AuthzServiceURL:          getEnvOrDefault("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		AuthzMTLSEnabled:         getEnvOrDefault("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:             getEnvOrDefault("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: getEnvOrDefault("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		JurisdictionRulesURL:     getEnvOrDefault("JURISDICTION_RULES_URL", "http://jurisdiction-rules-svc:8081"),
		FilingTypes:              splitList(os.Getenv("FILING_TYPES")),
		Tier:                     tier,
		Relay:                    relay,
		EventStrictPayload:       strict,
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
