package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	// EventResidencyRegion (EVENT_RESIDENCY_REGION) is the authoritative regional data-bearing context stamped on
	// every event (ZS-EVENT-001 section 4). Required.
	EventResidencyRegion string
	Port                 string
	DatabaseURL          string
	KafkaBrokers         string
	KafkaEventsTopic     string
	AuthzServiceURL      string

	// AuthzMTLSEnabled opts this service into calling authorization-svc over
	// mutual TLS instead of plain HTTP. OFF by default — see internal/mtls.
	AuthzMTLSEnabled bool
	AuthzMTLSURL     string

	MTLSManagementServiceURL string

	// ESignProviders is the comma-separated list of provider adapters to
	// enable (ESIGN_PROVIDERS). Default empty = fail closed: no envelope can
	// be sent and no provider-asserted status recorded. No adapter is
	// implemented in this build, so any non-empty value fails startup.
	ESignProviders string

	// ContractLifecycleURL (CONTRACT_LIFECYCLE_URL) is where the contract approval check
	// is read. Empty means NOT_CONFIGURED: approval is recorded as unchecked, never verified.
	ContractLifecycleURL string

	// Outbox relay settings (OUTBOX_POLL_INTERVAL, OUTBOX_BATCH_SIZE, OUTBOX_BASE_BACKOFF, OUTBOX_MAX_BACKOFF). Each has
	// a safe default; an unparseable or non-positive value falls back to it. Retry never stops: these tune how fast.
	OutboxPollInterval time.Duration
	OutboxBatchSize    int
	OutboxBaseBackoff  time.Duration
	OutboxMaxBackoff   time.Duration
	// EventStrictPayload (EVENT_STRICT_PAYLOAD, directive A10): false (default) only reports a malformed legal event in the
	// log; true refuses to deliver it and quarantines its outbox row. Anything other than "true" or "false" is refused.
	EventStrictPayload bool
}

func Load() *Config {
	return &Config{
		EventResidencyRegion:     os.Getenv("EVENT_RESIDENCY_REGION"),
		Port:                     getEnv("PORT", "8148"),
		DatabaseURL:              getEnv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/zoiko_esignature_integration?sslmode=disable"),
		KafkaBrokers:             getEnv("KAFKA_BROKERS", "localhost:9092"),
		KafkaEventsTopic:         getEnv("KAFKA_EVENTS_TOPIC", "zoiko.esignature.integration.events"),
		AuthzServiceURL:          getEnv("AUTHZ_SERVICE_URL", "http://localhost:8081"),
		AuthzMTLSEnabled:         getEnv("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:             getEnv("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: getEnv("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		ESignProviders:           os.Getenv("ESIGN_PROVIDERS"),
		ContractLifecycleURL:     os.Getenv("CONTRACT_LIFECYCLE_URL"),
		OutboxPollInterval:       getDuration("OUTBOX_POLL_INTERVAL", 1500*time.Millisecond),
		OutboxBatchSize:          getPositiveInt("OUTBOX_BATCH_SIZE", 50),
		OutboxBaseBackoff:        getDuration("OUTBOX_BASE_BACKOFF", 2*time.Second),
		OutboxMaxBackoff:         getDuration("OUTBOX_MAX_BACKOFF", 5*time.Minute),
		EventStrictPayload:       strings.TrimSpace(os.Getenv("EVENT_STRICT_PAYLOAD")) == "true",
	}
}

// Validate refuses a configuration that sends the caller's identity over plain HTTP outside a developer environment
// (see CheckInternalLinks).
func (c *Config) Validate() error {
	if v := strings.TrimSpace(os.Getenv("EVENT_STRICT_PAYLOAD")); v != "" && v != "true" && v != "false" {
		return fmt.Errorf("EVENT_STRICT_PAYLOAD must be \"true\" or \"false\", got %q", v)
	}
	tier, err := ResolveTier(os.Getenv)
	if err != nil {
		return err
	}
	return CheckInternalLinks(tier, os.Getenv(RetiredPlaintextOverride) != "", Link{Env: "CONTRACT_LIFECYCLE_URL", URL: c.ContractLifecycleURL})
}

func getDuration(key string, fallback time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(key)); err == nil && d > 0 {
		return d
	}
	return fallback
}

func getPositiveInt(key string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil && n > 0 {
		return n
	}
	return fallback
}

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}
