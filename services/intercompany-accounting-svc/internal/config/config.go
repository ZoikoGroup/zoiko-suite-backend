package config

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Env  string
	Port int

	DB DBConfig

	Kafka KafkaConfig

	// EventResidencyRegion is the residencyregion every event this service
	// emits carries (ZS-EVENT-001 §4: required, "authoritative regional
	// data-bearing context"). Deliberately NO default: a wrong region
	// silently stamped on every financial event is worse than refusing to
	// start. EVENT_RESIDENCY_REGION, a lower-case code such as "uk" or
	// "eu-west".
	EventResidencyRegion string

	AuthZServiceURL  string
	LedgerServiceURL string
	// TenantRegistryURL is tenant-entity-registry-svc's own base URL —
	// ACC-11's own real dependency for closing "Entity loses group
	// relationship mid-period" (see internal/entityregistry's doc comment).
	TenantRegistryURL string

	// AuthzMTLSEnabled/AuthzMTLSURL wire this service into the material-path
	// mTLS pilot (see authorization-svc/internal/mtls's doc comment).
	// Disabled by default — AuthZServiceURL (plain HTTP) keeps being used
	// unless explicitly turned on.
	AuthzMTLSEnabled         bool
	AuthzMTLSURL             string
	MTLSManagementServiceURL string

	OTELExporterEndpoint string

	// The workload port (tracker TR-05d4b, internal/workload): WORKLOAD_MTLS_ENABLED=true serves the router a second
	// time over mutual TLS on WORKLOAD_MTLS_PORT (default 8449), to the service names in WORKLOAD_CLIENTS (CSV, default
	// treasury-svc), each with its own certificate-bound envelope. Its certificate is provisioned from
	// MTLS_MANAGEMENT_SERVICE_URL with the token in MTLS_BOOTSTRAP_TOKEN_PATH.
	WorkloadMTLSEnabled    bool
	WorkloadMTLSPort       int
	WorkloadClients        []string
	MTLSBootstrapTokenPath string
}

type DBConfig struct {
	Host     string
	Port     int
	Name     string
	User     string
	Password string
	SSLMode  string
}

func (d DBConfig) DSN() string {
	if dsn := os.Getenv("TEST_DATABASE_URL"); dsn != "" {
		return dsn
	}
	return "host=" + d.Host +
		" port=" + strconv.Itoa(d.Port) +
		" dbname=" + d.Name +
		" user=" + d.User +
		" password=" + d.Password +
		" sslmode=" + d.SSLMode
}

type KafkaConfig struct {
	Brokers []string
	GroupID string
	Topic   string
}

func Load() (*Config, error) {
	region := os.Getenv("EVENT_RESIDENCY_REGION")
	if region == "" {
		return nil, errors.New("EVENT_RESIDENCY_REGION is required (e.g. uk, eu-west): every emitted event must carry its residency region")
	}
	return &Config{
		EventResidencyRegion: region,
		Env:                  env("ENV", "local"),
		Port:                 envInt("PORT", 8105),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "intercompany_accounting"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
		},
		Kafka: KafkaConfig{
			Brokers: strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID: env("KAFKA_GROUP_ID", "intercompany-accounting-svc"),
			Topic:   env("KAFKA_EVENTS_TOPIC", "zoiko.intercompany.events"),
		},
		AuthZServiceURL:   env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		LedgerServiceURL:  env("LEDGER_SERVICE_URL", "http://general-ledger-svc:8098"),
		TenantRegistryURL: env("TENANT_REGISTRY_URL", "http://tenant-entity-registry-svc:8081"),

		AuthzMTLSEnabled:         env("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:             env("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),

		OTELExporterEndpoint: env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),

		WorkloadMTLSEnabled:    os.Getenv("WORKLOAD_MTLS_ENABLED") == "true",
		WorkloadMTLSPort:       envInt("WORKLOAD_MTLS_PORT", 8449),
		WorkloadClients:        workloadClients(env("WORKLOAD_CLIENTS", "treasury-svc")),
		MTLSBootstrapTokenPath: env("MTLS_BOOTSTRAP_TOKEN_PATH", ""),
	}, nil
}

// workloadClients splits WORKLOAD_CLIENTS (CSV) into the service names the workload port admits.
func workloadClients(raw string) []string {
	var out []string
	for _, c := range strings.Split(raw, ",") {
		if c = strings.TrimSpace(c); c != "" {
			out = append(out, c)
		}
	}
	return out
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
