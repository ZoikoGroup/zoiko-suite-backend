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

	EmployeeMasterURL      string
	EmploymentContractsURL string
	CompensationURL        string
	// BenefitsURL is benefits-svc, read by WFP-03 payroll input batches.
	BenefitsURL string

	// LedgerServiceURL is general-ledger-svc, the ONLY way payroll reaches the ledger.
	// GLPostingPrincipalID is the service identity the dispatcher posts as; it must
	// hold GL_POSTING_EXECUTE and GL_POSTING_REVERSE. AccountingBook is the single
	// default book (carried, not sent: the ledger has no book field yet).
	LedgerServiceURL string
	// LedgerKernelBookID, when set, posts payroll results through the accounting kernel of general-ledger-svc into this accounting book
	// (as PAYROLL.RESULT_ACCEPTED events) instead of the legacy posting command. Empty keeps the legacy path. Reversals are unchanged.
	LedgerKernelBookID string

	// CounterpartyURL validates WFP-06 liability authorities; PaymentStatusURL is the Banking
	// evidence for a settlement. Both fail closed.
	CounterpartyURL  string
	PaymentStatusURL string

	// WFP-07 payment instruction dependencies (all fail closed).
	PayeeBankingURL     string
	TreasuryURL         string
	PolicyURL           string
	PaymentAdapterURL   string
	HighValueSignatures int
	// RequiredRunApprovals is how many independent signers approve a payroll run's calculation
	// snapshot before it can be finalized (owner decision D04: 2).
	RequiredRunApprovals int
	// FilingTrackerURL is filing-tracker-svc, which owns statutory filings and the
	// authority's answer. CloseRequiresFiling makes a payroll run with no registered
	// filing block the close gate (default true: nothing here can say a run owes no
	// return, spec decision D07); false reports it as a warning instead.
	FilingTrackerURL    string
	CloseRequiresFiling bool
	// Reporting-currency translation (spec F10, owner decision D06). None of these has a default:
	// until the owner sets the reporting currency, rate type and date basis, the run's
	// translation reports NOT_CONFIGURED. Rates are read from the tenant registry (REF-03).
	TenantRegistryURL string
	// ReconTolerance is the approved absolute reconciliation tolerance (owner decision D03).
	// Empty is an exact comparison.
	ReconTolerance       string
	ReportingCurrency    string
	FXRateType           string
	FXDateBasis          string
	FXSetName            string
	FXVia                string
	GLPostingPrincipalID string
	AccountingBook       string
	PostingIntervalSecs  int
	// PayrollTaxURL, PayrollTaxMode and PayrollTaxEngineCertified: in "engine" mode (the default) a calculation takes
	// each employee's tax from payroll-tax-svc and fails closed; "placeholder" keeps the legacy rate. Certified is the
	// operator's declaration about that engine and only removes the TAX_ENGINE_UNCERTIFIED label.
	PayrollTaxURL             string
	PayrollTaxMode            string
	PayrollTaxEngineCertified bool
	// RetentionRegistryURL is the read-only source of legal holds and retention policy for the disposition guard.
	RetentionRegistryURL string
	// BankingRefreshIntervalSecs and LiabilityDueSweepIntervalSecs drive the two background loops; 0 disables a loop.
	BankingRefreshIntervalSecs    int
	BankingRefreshPrincipalID     string
	LiabilityDueSweepIntervalSecs int

	// Workforce handoff (HR to Payroll, owner decision D01): Payroll consumes handoff requests from
	// workforce-console-svc's event topic and answers them over HTTP as its own service identity.
	WorkforceConsoleURL         string
	WorkforceHandoffEnabled     bool
	WorkforceHandoffTopic       string
	WorkforceHandoffGroupID     string
	WorkforceHandoffPrincipalID string

	// DefaultTaxRate is applied to a payslip's taxable amount when no
	// jurisdiction rule is available. A placeholder until payroll-tax-svc
	// is wired in; 0.20 preserves the rate this service used before the
	// figure was made configurable.
	DefaultTaxRate  float64
	AuthZServiceURL string

	// AuthzMTLSEnabled/AuthzMTLSURL wire this service into the material-path
	// mTLS pilot (see authorization-svc/internal/mtls's doc comment).
	// Disabled by default — AuthZServiceURL (plain HTTP) keeps being used
	// unless explicitly turned on.
	AuthzMTLSEnabled         bool
	AuthzMTLSURL             string
	MTLSManagementServiceURL string

	OTELExporterEndpoint string
}

type DBConfig struct {
	Host     string
	Port     int
	Name     string
	User     string
	Password string
	SSLMode  string

	// Schema is the Postgres schema holding this service's tables, applied to
	// the connection as search_path.
	//
	// Empty means the server default, which is what the database-per-service
	// compose estate uses: the service owns a whole database and its tables sit
	// in that database's public schema.
	//
	// A managed single-database host cannot express the 63 databases
	// deployments/init-db.sh creates, so each service gets a schema instead. The
	// migrations need no change - they say CREATE TABLE, which lands wherever
	// search_path points.
	//
	// A schema named here that does not exist is NOT a connect-time error:
	// Postgres drops unresolvable entries from search_path silently, so the
	// failure surfaces on the first query as "relation ... does not exist".
	// Check the schema exists and that DB_USER holds USAGE on it.
	Schema string

	// Options is appended to the DSN verbatim, for pgx settings that vary by
	// deployment rather than by service.
	//
	// The case this exists for is connection pooling. pgx defaults to cached
	// NAMED prepared statements, which PgBouncer in transaction mode breaks: the
	// statement is prepared on one server connection and executed on another.
	// The error surfaces only under concurrency, so it passes every smoke test
	// and then fails in production.
	//
	//	DB_OPTIONS="default_query_exec_mode=exec statement_cache_capacity=0"
	//
	// Leave empty when connecting to a database directly.
	Options string
}

func (d DBConfig) DSN() string {
	if dsn := os.Getenv("TEST_DATABASE_URL"); dsn != "" {
		return dsn
	}
	dsn := "host=" + d.Host +
		" port=" + strconv.Itoa(d.Port) +
		" dbname=" + d.Name +
		" user=" + d.User +
		" password=" + quoteDSNValue(d.Password) +
		" sslmode=" + d.SSLMode
	if d.Schema != "" {
		dsn += " search_path=" + d.Schema
	}
	if d.Options != "" {
		dsn += " " + d.Options
	}
	return dsn
}

// quoteDSNValue renders v as a single-quoted keyword/value DSN literal.
//
// The password was interpolated bare, which silently produces a malformed DSN
// for any value containing a space or a quote - and a managed host generates
// exactly those. pgx then reports a parse or authentication failure that points
// at the credential rather than at the encoding of it.
func quoteDSNValue(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(v); i++ {
		if c := v[i]; c == '\'' || c == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(v[i])
	}
	b.WriteByte('\'')
	return b.String()
}

type KafkaConfig struct {
	Brokers []string
	GroupID string
	Topic   string
}

func Load() (*Config, error) {
	return &Config{
		Env:  env("ENV", "local"),
		Port: envInt("PORT", 8110),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "payroll_run"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
			Schema:   env("DB_SCHEMA", ""),
			Options:  env("DB_OPTIONS", ""),
		},
		Kafka: KafkaConfig{
			Brokers: strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID: env("KAFKA_GROUP_ID", "payroll-run-svc"),
			Topic:   env("KAFKA_EVENTS_TOPIC", "zoiko.payroll.events"),
		},
		EmployeeMasterURL:             env("EMPLOYEE_MASTER_URL", "http://employee-master-svc:8108"),
		EmploymentContractsURL:        env("EMPLOYMENT_CONTRACTS_URL", "http://employment-contracts-svc:8109"),
		CompensationURL:               env("COMPENSATION_URL", "http://compensation-svc:8111"),
		BenefitsURL:                   env("BENEFITS_URL", "http://benefits-svc:8112"),
		LedgerServiceURL:              env("LEDGER_SERVICE_URL", "http://general-ledger-svc:8098"),
		LedgerKernelBookID:            env("LEDGER_KERNEL_BOOK_ID", ""),
		CounterpartyURL:               env("COUNTERPARTY_URL", "http://counterparty-management-svc:8124"),
		PaymentStatusURL:              env("PAYMENT_STATUS_URL", "http://payment-status-svc:8163"),
		PayeeBankingURL:               env("PAYEE_BANKING_URL", "http://payee-banking-identity-svc:8166"),
		TreasuryURL:                   env("TREASURY_URL", "http://treasury-svc:8103"),
		PolicyURL:                     env("POLICY_URL", "http://policy-svc:8085"),
		PayrollTaxURL:                 env("PAYROLL_TAX_URL", "http://payroll-tax-svc:8113"),
		PayrollTaxMode:                env("PAYROLL_TAX_MODE", "engine"),
		PayrollTaxEngineCertified:     env("PAYROLL_TAX_ENGINE_CERTIFIED", "false") == "true",
		RetentionRegistryURL:          env("RETENTION_REGISTRY_URL", "http://retention-registry-svc:8148"),
		PaymentAdapterURL:             env("PAYMENT_INITIATION_ADAPTER_URL", "http://payment-initiation-adapter-svc:8162"),
		HighValueSignatures:           envInt("PAYROLL_PAYMENT_HIGH_VALUE_SIGNATURES", 2),
		RequiredRunApprovals:          envInt("PAYROLL_RUN_REQUIRED_APPROVALS", 2),
		FilingTrackerURL:              env("FILING_TRACKER_URL", "http://filing-tracker-svc:8131"),
		CloseRequiresFiling:           env("PAYROLL_CLOSE_REQUIRES_FILING", "true") != "false",
		ReconTolerance:                strings.TrimSpace(env("PAYROLL_RECON_TOLERANCE", "")),
		TenantRegistryURL:             env("TENANT_REGISTRY_URL", "http://tenant-entity-registry-svc:8081"),
		ReportingCurrency:             strings.ToUpper(strings.TrimSpace(env("PAYROLL_REPORTING_CURRENCY", ""))),
		FXRateType:                    strings.ToUpper(strings.TrimSpace(env("PAYROLL_FX_RATE_TYPE", ""))),
		FXDateBasis:                   strings.ToUpper(strings.TrimSpace(env("PAYROLL_FX_DATE_BASIS", ""))),
		FXSetName:                     strings.TrimSpace(env("PAYROLL_FX_SET_NAME", "")),
		FXVia:                         strings.ToUpper(strings.TrimSpace(env("PAYROLL_FX_VIA", ""))),
		GLPostingPrincipalID:          env("GL_POSTING_PRINCIPAL_ID", "payroll-run-svc"),
		AccountingBook:                env("PAYROLL_ACCOUNTING_BOOK", "PRIMARY"),
		PostingIntervalSecs:           envInt("PAYROLL_POSTING_INTERVAL_SECONDS", 5),
		BankingRefreshIntervalSecs:    envInt("BANKING_REFRESH_INTERVAL_SECONDS", 30),
		BankingRefreshPrincipalID:     env("BANKING_REFRESH_PRINCIPAL_ID", "payroll-run-svc"),
		LiabilityDueSweepIntervalSecs: envInt("LIABILITY_DUE_SWEEP_INTERVAL_SECONDS", 3600),
		WorkforceConsoleURL:           env("WORKFORCE_CONSOLE_URL", "http://workforce-console-svc:8193"),
		WorkforceHandoffEnabled:       env("WORKFORCE_HANDOFF_ENABLED", "true") != "false",
		WorkforceHandoffTopic:         env("WORKFORCE_HANDOFF_TOPIC", "zoiko.workforce-console.events"),
		WorkforceHandoffGroupID:       env("WORKFORCE_HANDOFF_GROUP_ID", "payroll-run-svc-workforce-handoff"),
		WorkforceHandoffPrincipalID:   env("WORKFORCE_HANDOFF_PRINCIPAL_ID", "payroll-run-svc"),
		DefaultTaxRate:                envFloat("PAYROLL_DEFAULT_TAX_RATE", 0.20),
		AuthZServiceURL:               env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),

		AuthzMTLSEnabled:         env("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:             env("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),

		OTELExporterEndpoint: env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),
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

// envFloat reads a float setting, falling back to def when unset or unparseable.
func envFloat(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}
