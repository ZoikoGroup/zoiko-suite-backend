package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration for treasury-svc.
type Config struct {
	Env  string
	Port int

	DB DBConfig

	Kafka KafkaConfig

	// EventResidencyRegion is the authoritative regional data-bearing context
	// for outbox events (ZS-EVENT-001 §4). Required at startup.
	EventResidencyRegion string

	// AuthZServiceURL is the base URL of authorization-svc.
	AuthZServiceURL string

	// AuthzMTLSEnabled turns on the opt-in mTLS client pilot for calls to
	// authorization-svc. Off by default — behavior is unchanged unless
	// explicitly enabled.
	AuthzMTLSEnabled bool

	// AuthzMTLSURL is the base URL of authorization-svc's mTLS listener,
	// used only when AuthzMTLSEnabled is true.
	AuthzMTLSURL string

	// MTLSManagementServiceURL is the base URL of mtls-management-svc, used
	// to provision this service's client certificate when AuthzMTLSEnabled
	// is true.
	MTLSManagementServiceURL string
	// MTLSBootstrapTokenPath (MTLS_BOOTSTRAP_TOKEN_PATH) is the file holding this service's mTLS self-provisioning
	// token (a mounted secret, never an environment value).
	MTLSBootstrapTokenPath string

	// FXRateSourceMode (FX_RATE_SOURCE_MODE) is where BNK-10 exposure takes its exchange rate: "off" (default:
	// treasury's own fx_rates) or "registry" (REF-03, tenant-entity-registry-svc: the approved SPOT rate; treasury's
	// own fx_rates take no new rates). Anything else fails startup.
	FXRateSourceMode string
	// TenantRegistryURL is tenant-entity-registry-svc: REF-01 (every FX exposure reads the legal entity's functional
	// currency there, TR-17b1) and REF-03. TenantRegistryMTLSURL (TENANT_REGISTRY_MTLS_URL) is its mTLS listener: when
	// set, treasury provisions its mTLS identity at startup and reads the registry there (outside local the
	// registry's identity gate refuses unverified callers).
	TenantRegistryURL     string
	TenantRegistryMTLSURL string
	// FXRateMaxAgeDays (FX_RATE_MAX_AGE_DAYS, default 31, 0 to 366) is how old a REF-03 rate exposure may use. A
	// rate older than a day is still flagged stale (FXRateStalenessThreshold); one older than this is not used.
	FXRateMaxAgeDays int
	// FXRateRegistryTimeout (FX_RATE_REGISTRY_TIMEOUT, default 2s) bounds one registry read (REF-01 or REF-03).
	FXRateRegistryTimeout time.Duration

	// LedgerServiceURL is the base URL of general-ledger-svc.
	LedgerServiceURL string

	// APServiceURL is the base URL of accounts-payable-svc.
	APServiceURL string

	// ARServiceURL is the base URL of accounts-receivable-svc.
	ARServiceURL string

	// ObligationsServiceURL is the base URL of obligations-svc.
	ObligationsServiceURL string

	// PaymentAdapterServiceURL is the base URL of
	// payment-initiation-adapter-svc (BNK-06), used by BNK-09's
	// ExecuteTreasuryTransfer to actually submit a payment.
	PaymentAdapterServiceURL string

	// IntercompanyServiceURL is the base URL of
	// intercompany-accounting-svc, used by BNK-09's
	// ExecuteTreasuryTransfer for cross-entity transfers only.
	IntercompanyServiceURL string
	// AccountingPeriodURL is accounting-period-svc (REF-05, TR-16b): the period a
	// cross-entity transfer's journal is posted into. Empty refuses every such
	// journal (503), never posts one to a guessed period.
	AccountingPeriodURL string

	// BankingConnectorServiceURL is the base URL of banking-connector-svc
	// (BNK-02), used by BNK-01's ListConnectionOptions to read the
	// connection/payment options available for a bank account — data this
	// service has never owned, and doesn't start owning now.
	BankingConnectorServiceURL string

	// CurrencyRegistryURL is currency-registry-svc's (REF-02) base URL —
	// the platform's one real currency-reference service. BNK-09's
	// CreateTreasuryTransfer/AmendTreasuryTransfer resolve each currency's
	// real minor-unit count from it rather than applying a single
	// hardcoded decimal-places rule to every currency. Empty disables the
	// check (internal/handler.CurrencyClient is nil-safe), same convention
	// as BankingConnectorServiceURL above.
	CurrencyRegistryURL string

	// OTELExporterEndpoint is where telemetry sends trace data.
	OTELExporterEndpoint string

	// TokenizationEnforced turns on real server-side tokenization (via
	// key-management-svc) of bank account numbers at write time (Security
	// Standard §14, S3 Restricted; internal/tokenization) — BNK-01's own
	// "Security/KMS/Tokenization" dependency and RotateAccountIdentifierToken
	// command. Disabled by default: while false, RegisterBankAccount and
	// RotateAccountIdentifierToken behave EXACTLY as before — the caller's
	// own MaskedAccountNumber/NewMaskedAccountNumber string is stored as
	// given, a documented known gap (SPEC_DEVIATIONS), not a fix. Same
	// migration-state-with-an-end convention as banking-connector-svc's and
	// payee-banking-identity-svc's identical flag.
	TokenizationEnforced   bool
	TokenizationServiceURL string

	tokenizationEnforcedRaw string

	// Workload is how a return's correction reaches general-ledger-svc and intercompany-accounting-svc (TR-05d4c):
	// see WorkloadConfig.
	Workload WorkloadConfig

	// PostingResumer posts settled cross-entity transfers and retries return corrections pending on an outage, as
	// treasury's workload, and alerts overdue transfers (TR-05b3): see tr05b3_posting_resumer.go.
	PostingResumer PostingResumerConfig
}

// Validate reports configuration the service must not start with.
//
// TOKENIZATION_ENFORCED is parsed strictly, the same way
// banking-connector-svc's and payee-banking-identity-svc's identical flag
// is: AUTHZ_MTLS_ENABLED-style parsing (== "true") would read a typo such as
// "True" or "yes" as false and silently store raw account numbers on a
// deployment that asked for tokenization; for a protection flag that is
// fail-open, so anything other than "true", "false" or unset refuses to
// start.
func (c *Config) Validate() error {
	switch c.tokenizationEnforcedRaw {
	case "", "false", "true":
	default:
		return fmt.Errorf("TOKENIZATION_ENFORCED must be \"true\" or \"false\", got %q", c.tokenizationEnforcedRaw)
	}
	if c.TokenizationEnforced && c.TokenizationServiceURL == "" {
		return fmt.Errorf("TOKENIZATION_ENFORCED is true but TOKENIZATION_SERVICE_URL is empty")
	}
	return nil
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

// KafkaConfig mirrors every other producer in this platform.
type KafkaConfig struct {
	Brokers []string
	GroupID string
	Topic   string

	// BankStatementEventsTopic and BankStatementConsumerGroupID are
	// treasury-svc's first event CONSUMER (BNK-08's BankStatementAccepted
	// listener) — mirrors bank-reconciliation-svc's own
	// PaymentStatusEventsTopic/ConflictConsumerGroupID split from its
	// outbox-producer Topic above.
	BankStatementEventsTopic     string
	BankStatementConsumerGroupID string

	// PaymentStatusEventsTopic and PaymentStatusConsumerGroupID: TR-05's
	// consumer of payment-status-svc (BNK-07) payment execution states, so
	// a transfer completes on settlement, not submission.
	PaymentStatusEventsTopic     string
	PaymentStatusConsumerGroupID string

	// InboundTransferCreditConsumerGroupID: TR-05c3's consumer of banking-connector-svc's confirmed (and reversed)
	// inbound settlements classified TRANSFER, on BankStatementEventsTopic (Banking's own events topic).
	InboundTransferCreditConsumerGroupID string
}

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	eventResidencyRegion := env("EVENT_RESIDENCY_REGION", "")
	if eventResidencyRegion == "" {
		return nil, fmt.Errorf("EVENT_RESIDENCY_REGION is required")
	}
	fxMode := strings.ToLower(strings.TrimSpace(os.Getenv("FX_RATE_SOURCE_MODE")))
	switch fxMode {
	case "", "off":
		fxMode = "off"
	case "registry":
	default:
		return nil, fmt.Errorf("invalid FX_RATE_SOURCE_MODE %q: allowed values are off or registry", os.Getenv("FX_RATE_SOURCE_MODE"))
	}
	fxMaxAge := 31
	if v := strings.TrimSpace(os.Getenv("FX_RATE_MAX_AGE_DAYS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 366 {
			return nil, fmt.Errorf("FX_RATE_MAX_AGE_DAYS %q must be an integer from 0 to 366", v)
		}
		fxMaxAge = n
	}
	fxTimeout := 2 * time.Second
	if v := strings.TrimSpace(os.Getenv("FX_RATE_REGISTRY_TIMEOUT")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("FX_RATE_REGISTRY_TIMEOUT %q must be a positive duration such as 2s", v)
		}
		fxTimeout = d
	}
	cfg := &Config{
		FXRateSourceMode:      fxMode,
		TenantRegistryURL:     env("TENANT_REGISTRY_URL", "http://tenant-entity-registry-svc:8081"),
		TenantRegistryMTLSURL: os.Getenv("TENANT_REGISTRY_MTLS_URL"),
		FXRateMaxAgeDays:      fxMaxAge,
		FXRateRegistryTimeout: fxTimeout,
		Env:                   env("ENV", "local"),
		Port:                  envInt("PORT", 8103),
		EventResidencyRegion:  eventResidencyRegion,
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "treasury"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
		},
		Kafka: KafkaConfig{
			Brokers:                      strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID:                      env("KAFKA_GROUP_ID", "treasury-svc"),
			Topic:                        env("KAFKA_EVENTS_TOPIC", "zoiko.treasury.events"),
			BankStatementEventsTopic:     env("BANK_STATEMENT_EVENTS_TOPIC", "zoiko.banking.connector.events"),
			BankStatementConsumerGroupID: env("BANK_STATEMENT_CONSUMER_GROUP_ID", "treasury-svc-cash-position"),
			PaymentStatusEventsTopic:     env("PAYMENT_STATUS_EVENTS_TOPIC", "zoiko.payment-status.events"),
			PaymentStatusConsumerGroupID: env("PAYMENT_STATUS_CONSUMER_GROUP_ID", "treasury-svc-transfer-settlement"),

			// TR-05c3: Banking's TRANSFER credits, on BankStatementEventsTopic.
			InboundTransferCreditConsumerGroupID: env("INBOUND_TRANSFER_CREDIT_CONSUMER_GROUP_ID", "treasury-svc-transfer-credits"),
		},
		AuthZServiceURL:            env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		AuthzMTLSEnabled:           env("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:               env("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL:   env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		MTLSBootstrapTokenPath:     env("MTLS_BOOTSTRAP_TOKEN_PATH", ""),
		LedgerServiceURL:           env("LEDGER_SERVICE_URL", "http://general-ledger-svc:8098"),
		APServiceURL:               env("AP_SERVICE_URL", "http://accounts-payable-svc:8099"),
		ARServiceURL:               env("AR_SERVICE_URL", "http://accounts-receivable-svc:8101"),
		ObligationsServiceURL:      env("OBLIGATIONS_SERVICE_URL", "http://obligations-svc:8088"),
		PaymentAdapterServiceURL:   env("PAYMENT_ADAPTER_SERVICE_URL", "http://payment-initiation-adapter-svc:8162"),
		IntercompanyServiceURL:     env("INTERCOMPANY_SERVICE_URL", "http://intercompany-accounting-svc:8105"),
		AccountingPeriodURL:        env("ACCOUNTING_PERIOD_URL", "http://accounting-period-svc:8174"),
		BankingConnectorServiceURL: env("BANKING_CONNECTOR_SERVICE_URL", "http://banking-connector-svc:8145"),
		CurrencyRegistryURL:        env("CURRENCY_REGISTRY_URL", "http://currency-registry-svc:8172"),
		OTELExporterEndpoint:       env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),
		TokenizationEnforced:       os.Getenv("TOKENIZATION_ENFORCED") == "true",
		TokenizationServiceURL:     env("TOKENIZATION_SERVICE_URL", "http://key-management-svc:8143"),
		tokenizationEnforcedRaw:    os.Getenv("TOKENIZATION_ENFORCED"),
	}
	if err := loadWorkload(cfg); err != nil {
		return nil, err
	}
	if err := loadPostingResumer(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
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
