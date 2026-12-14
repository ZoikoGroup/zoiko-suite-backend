package config

import (
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Env  string
	Port int

	DB DBConfig

	Kafka KafkaConfig

	AuthZServiceURL string

	// AuthzMTLSEnabled/AuthzMTLSURL wire this service into the material-path
	// mTLS pilot (see authorization-svc/internal/mtls's doc comment).
	// Disabled by default — AuthZServiceURL (plain HTTP) keeps being used
	// unless explicitly turned on.
	AuthzMTLSEnabled         bool
	AuthzMTLSURL             string
	MTLSManagementServiceURL string

	// ComplianceServiceURL is where the mandatory "identity and eligibility"
	// onboarding prerequisite (AT-10) is read. EligibilityPrincipalID is the
	// service identity the read is made as.
	ComplianceServiceURL   string
	EligibilityPrincipalID string

	// In-app notifications (F11) and the leave escalation (owner decisions, 7 Dec 2026).
	// The escalation goes to ONE configured HR contact, so it is tied to one tenant:
	// it runs only when both EscalationTenantID and EscalationPrincipalID are set.
	NotificationsEnabled   bool
	NotificationServiceURL string
	NotifierPrincipalID    string
	LeaveServiceURL        string
	EscalationTenantID     string
	EscalationPrincipalID  string
	EscalationWorkingDays  int
	EscalationIntervalSecs int

	OTELExporterEndpoint string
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
	return &Config{
		Env:  env("ENV", "local"),
		Port: envInt("PORT", 8193),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "workforce_console"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
		},
		Kafka: KafkaConfig{
			Brokers: strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID: env("KAFKA_GROUP_ID", "workforce-console-svc"),
			Topic:   env("KAFKA_EVENTS_TOPIC", "zoiko.workforcecon.events"),
		},
		AuthZServiceURL:        env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		ComplianceServiceURL:   env("COMPLIANCE_SERVICE_URL", "http://workforce-compliance-svc:8118"),
		EligibilityPrincipalID: env("ELIGIBILITY_PRINCIPAL_ID", "workforce-console-svc"),
		NotificationsEnabled:   env("NOTIFICATIONS_ENABLED", "true") == "true",
		NotificationServiceURL: env("NOTIFICATION_SERVICE_URL", "http://notification-svc:8133"),
		NotifierPrincipalID:    env("NOTIFIER_PRINCIPAL_ID", "workforce-console-svc"),
		LeaveServiceURL:        env("LEAVE_SERVICE_URL", "http://leave-absence-svc:8115"),
		EscalationTenantID:     env("ESCALATION_TENANT_ID", ""),
		EscalationPrincipalID:  env("ESCALATION_PRINCIPAL_ID", ""),
		EscalationWorkingDays:  envInt("ESCALATION_WORKING_DAYS", 2),
		EscalationIntervalSecs: envInt("ESCALATION_INTERVAL_SECS", 600),
		OTELExporterEndpoint:   env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),

		AuthzMTLSEnabled:         env("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:             env("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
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
