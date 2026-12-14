package config

import (
	"os"
	"strconv"
	"strings"
)

// Config holds all runtime configuration for purchase-order-svc.
type Config struct {
	Env  string
	Port int

	DB DBConfig

	Kafka KafkaConfig

	// AuthZServiceURL is the base URL of authorization-svc. Issue/Amend/Close
	// are all checked against it synchronously before applying — no service
	// self-authorizes (doctrine, 03-microservices.md). Fail-closed:
	// unreachable authorization-svc rejects the action, see internal/authz.
	AuthZServiceURL string

	// AuthzMTLSEnabled opts this service into the mTLS pilot for calls to
	// authorization-svc (see internal/mtls). OFF by default — must not
	// change default runtime behavior when unset.
	AuthzMTLSEnabled bool

	// AuthzMTLSURL is authorization-svc's mTLS listener, used instead of
	// AuthZServiceURL when AuthzMTLSEnabled is true.
	AuthzMTLSURL string

	// MTLSManagementServiceURL is mtls-management-svc's base URL, used to
	// provision this service's client-side mTLS identity when
	// AuthzMTLSEnabled is true.
	MTLSManagementServiceURL string

	// PurchaseRequestServiceURL is purchase-request-svc's base URL. When a
	// caller supplies purchase_request_id on Issue, this service verifies —
	// synchronously, fail-closed — that the referenced request is real,
	// belongs to the same tenant/legal entity, and is APPROVED, rather than
	// trusting the caller's claim (see internal/purchaserequest).
	PurchaseRequestServiceURL string

	// SupplierProfileServiceURL is supplier-financial-profile-svc (AP-01), asked
	// whether a supplier may receive NEW purchase orders. Fail-closed.
	SupplierProfileServiceURL string

	// ProcurementWorkflowServiceURL is procurement-workflow-svc, consulted to verify
	// an approved procurement case as the approval basis of the legacy direct-issue.
	ProcurementWorkflowServiceURL string
	// ContractServiceURL is contract-lifecycle-svc, consulted to verify the contract
	// an order is placed under.
	ContractServiceURL string

	// HighValueThreshold: a PO whose total exceeds it needs PO_APPROVE_HIGHVALUE to
	// approve (0 = disabled).
	HighValueThreshold float64

	// OverTolerancePercent is how far received/invoiced quantity may exceed the
	// ordered quantity before a progress push is refused (0 = never exceed).
	OverTolerancePercent float64

	// OTELExporterEndpoint is where internal/telemetry sends OTLP/HTTP
	// traces (03-microservices.md §3.8's Observability Baseline).
	OTELExporterEndpoint string
}

// DBConfig holds PostgreSQL connection parameters.
type DBConfig struct {
	Host     string
	Port     int
	Name     string
	User     string
	Password string
	SSLMode  string
}

func (d DBConfig) DSN() string {
	return "host=" + d.Host +
		" port=" + strconv.Itoa(d.Port) +
		" dbname=" + d.Name +
		" user=" + d.User +
		" password=" + d.Password +
		" sslmode=" + d.SSLMode
}

// KafkaConfig mirrors every other producer in this platform's shape exactly.
type KafkaConfig struct {
	Brokers []string
	GroupID string
	Topic   string
}

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	return &Config{
		Env: env("ENV", "local"),
		// 8129: 8080-8128 are already taken by every other service built so
		// far (corporate-tax-svc claimed 8128) — see docker-compose.yml.
		Port: envInt("PORT", 8129),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "purchase_order"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
		},
		Kafka: KafkaConfig{
			Brokers: strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID: env("KAFKA_GROUP_ID", "purchase-order-svc"),
			Topic:   env("KAFKA_EVENTS_TOPIC", "zoiko.purchase-order.events"),
		},
		AuthZServiceURL:               env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		AuthzMTLSEnabled:              env("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:                  env("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL:      env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		PurchaseRequestServiceURL:     env("PURCHASE_REQUEST_SERVICE_URL", "http://purchase-request-svc:8100"),
		SupplierProfileServiceURL:     env("SUPPLIER_PROFILE_SERVICE_URL", "http://supplier-financial-profile-svc:8156"),
		ProcurementWorkflowServiceURL: env("PROCUREMENT_WORKFLOW_SERVICE_URL", "http://procurement-workflow-svc:8134"),
		ContractServiceURL:            env("CONTRACT_SERVICE_URL", "http://contract-lifecycle-svc:8119"),
		HighValueThreshold:            envFloat("PO_HIGH_VALUE_THRESHOLD", 0),
		OverTolerancePercent:          envFloat("PO_OVER_TOLERANCE_PERCENT", 0),
		OTELExporterEndpoint:          env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),
	}, nil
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

func envFloat(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n < 0 {
		return def
	}
	return n
}
