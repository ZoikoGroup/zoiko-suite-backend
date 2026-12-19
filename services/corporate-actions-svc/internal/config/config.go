package config

import (
	"fmt"
	"os"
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
	JurisdictionRulesURL string
	EvidenceReqURL       string
	// BoardResolutionsURL is board-resolutions-svc, used to verify that a
	// resolution_id attached to a corporate action exists and is PASSED.
	BoardResolutionsURL string
	// DocumentVaultURL and RetentionRegistryURL are document-vault-svc and retention-registry-svc, used by the document and
	// legal-hold checks on corporate records. They have NO default: unset, the checks read NOT_CHECKED (NOT_CONFIGURED).
	DocumentVaultURL     string
	RetentionRegistryURL string
	// RegistryCallbackSecret (REGISTRY_CALLBACK_SECRET) authenticates registry callbacks (HMAC-SHA256 over the body).
	// It has NO default: unset, the callback endpoint refuses every callback (503).
	RegistryCallbackSecret string

	// AuthzMTLSEnabled/AuthzMTLSURL wire this service into the material-path
	// mTLS pilot (see authorization-svc/internal/mtls's doc comment).
	// Disabled by default — AuthzServiceURL (plain HTTP) keeps being used
	// unless explicitly turned on.
	AuthzMTLSEnabled         bool
	AuthzMTLSURL             string
	MTLSManagementServiceURL string
}

func Load() (*Config, error) {
	region := os.Getenv("EVENT_RESIDENCY_REGION")
	if region == "" {
		return nil, fmt.Errorf("EVENT_RESIDENCY_REGION is required")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8123"
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	return &Config{
		EventResidencyRegion:   region,
		Port:                   port,
		DatabaseURL:            dbURL,
		KafkaBrokers:           getEnvOrDefault("KAFKA_BROKERS", "kafka:9092"),
		KafkaEventsTopic:       getEnvOrDefault("KAFKA_EVENTS_TOPIC", "zoiko.corporate-actions.events"),
		AuthzServiceURL:        getEnvOrDefault("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		JurisdictionRulesURL:   getEnvOrDefault("JURISDICTION_RULES_URL", "http://jurisdiction-rules-svc:8081"),
		EvidenceReqURL:         getEnvOrDefault("EVIDENCE_REQ_URL", "http://evidence-requirements-svc:8130"),
		BoardResolutionsURL:    getEnvOrDefault("BOARD_RESOLUTIONS_URL", "http://board-resolutions-svc:8122"),
		DocumentVaultURL:       os.Getenv("DOCUMENT_VAULT_URL"),
		RetentionRegistryURL:   os.Getenv("RETENTION_REGISTRY_URL"),
		RegistryCallbackSecret: os.Getenv("REGISTRY_CALLBACK_SECRET"),

		AuthzMTLSEnabled:         getEnvOrDefault("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:             getEnvOrDefault("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: getEnvOrDefault("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
	}, nil
}

func (c *Config) DSN() string {
	return c.DatabaseURL
}

func getEnvOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
