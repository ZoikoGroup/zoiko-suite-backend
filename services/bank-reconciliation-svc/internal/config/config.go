package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration for bank-reconciliation-svc.
type Config struct {
	Env  string
	Port int

	DB DBConfig

	Kafka KafkaConfig

	// AuthZServiceURL is the base URL of authorization-svc. The Approve
	// transition is checked against it synchronously before applying — no
	// service self-authorizes (doctrine, 03-microservices.md). Fail-closed:
	// unreachable authorization-svc rejects the action, see
	// internal/authz.HTTPClient.
	AuthZServiceURL string

	// AuthzMTLSEnabled/AuthzMTLSURL wire this service into the material-path
	// mTLS pilot (see authorization-svc/internal/mtls's doc comment).
	// Disabled by default — AuthZServiceURL (plain HTTP) keeps being used
	// unless explicitly turned on.
	AuthzMTLSEnabled         bool
	AuthzMTLSURL             string
	MTLSManagementServiceURL string

	// LedgerServiceURL is the base URL of general-ledger-svc. A MATCH action
	// verifies the caller-supplied journal_id is a real FINALIZED journal
	// there — status, legal entity, and net amount are all cross-checked —
	// before a statement line is allowed to transition to MATCHED.
	LedgerServiceURL string
	// TreasuryServiceURL is BNK-01 (treasury-svc), asked which legal entity owns a bank account (BR-11a).
	TreasuryServiceURL string
	// PaymentStatusServiceURL is BNK-07 (payment-status-svc), asked read-only for the verified settlement alias of a bank
	// reference (BR-04e, D4.1/D4.2). Used only while the matching engine is on.
	PaymentStatusServiceURL string

	// BankSideSource is BANK_SIDE_SOURCE (BR-11b): "legacy" (default, this
	// service's own statement-line register) or "bnk03" (BNK-03's accepted
	// statements, read from banking-connector-svc at BankingConnectorURL).
	// Anything else is a startup error: an unknown mode never silently picks a
	// source.
	BankSideSource string

	// BankingConnectorURL is the base URL of banking-connector-svc.
	// When a caller provides a transaction_id instead of a journal_id the
	// match path calls this service to verify the canonical transaction
	// before persisting the match. Optional: if empty, the GL path is used.
	BankingConnectorURL string

	// CloseServiceURL is the base URL of financial-close-svc. CertifyRun
	// checks it before writing a certificate — the same integration
	// general-ledger-svc already has for journal posting (see
	// internal/close/client.go's own doc comment) — so certification
	// against a CLOSED/LOCKED period is refused rather than silently
	// allowed.
	CloseServiceURL string

	// FinancialControlURL is the base URL of financial-control-svc, the single
	// authority for the governed tolerance a matching rule set references
	// (BR-04a). Resolved at pin time as the pinning principal; an answer that
	// fails verification, or an outage, refuses the pin (503/502), never a default.
	FinancialControlURL string

	// MatchingEnginePrincipalID is the service identity automatic matches are
	// recorded under (executed_by). It is configuration, never request input;
	// it can never certify a run and never confirm an automatic proposal.
	MatchingEnginePrincipalID string

	// RequireCertFingerprint is BANKREC_REQUIRE_CERT_FINGERPRINT (BR-13, CTO directive D1): when true, certify answers 428
	// unless the body carries the protected fingerprint from the certification preview. Default false until Finance
	// Controls confirms the field schema; a fingerprint that is sent is verified either way.
	RequireCertFingerprint bool

	// GovernedSupersede is BANKREC_RUN_SUPERSEDE_GOVERNED (BR-17h, CTO directive D3): when true a CERTIFIED run can be
	// superseded only through the governed request (request, independent approval, close-service period grant,
	// execution) and the plain reperform route refuses it. Default false until the owners authorize D3. The close
	// service's single-use grant contract (ACC-14) does not exist yet, so with this on execution fails closed (503).
	GovernedSupersede bool
	// MatchingEngine is BANKREC_MATCHING_ENGINE (BR-04b, CTO directive D4): enables POST /v1/reconciliation-runs/{id}/run-matching,
	// the engine that records unique exact matches under the run's pinned rules. Default false until Finance Controls approves the
	// rule sets (D4.4) and Treasury/GL settle the stable identity contract (D4.1/D4.2).
	MatchingEngine bool
	// RequirePredecessorChain is BANKREC_REQUIRE_PREDECESSOR_CHAIN (BR-17f, CTO directive D2.2): when true a run that carries an item
	// forward is refused certification if a day between the item's origin and the run has a statement or a run but no CERTIFIED run.
	// Default false until Finance Controls approves the reconciliation cadence; it needs no cadence to detect a skipped run.
	RequirePredecessorChain bool
	// IdempotencyArchiveLookup is BANKREC_IDEMPOTENCY_ARCHIVE_LOOKUP (CTO directive D7): an old-key retry whose hot row is
	// missing consults the archive instead of re-executing. Off by default: nothing is purged, so the hot table answers.
	IdempotencyArchiveLookup bool
	// IdempotencyAdmin is BANKREC_IDEMPOTENCY_ADMIN (CTO directive D7): enables the legal-hold, archive-verification and statistics
	// routes under /v1/idempotency-admin (permission BANKREC_IDEMPOTENCY_ADMIN). Default false. They never delete anything.
	IdempotencyAdmin bool
	// IdempotencyArchiveTenants is BANKREC_IDEMPOTENCY_ARCHIVE_TENANTS (comma-separated tenant UUIDs): the scheduled archiver runs
	// only for these (the table is row-level secured, so tenants cannot be discovered). Empty = no scheduled archiving.
	// IdempotencyArchiveInterval (BANKREC_IDEMPOTENCY_ARCHIVE_INTERVAL, default 24h), IdempotencyArchiveAge
	// (BANKREC_IDEMPOTENCY_ARCHIVE_AGE, default 720h; never below the 30-day minimum) and IdempotencyArchiveBatch
	// (BANKREC_IDEMPOTENCY_ARCHIVE_BATCH, default 1000). The archiver only copies; nothing is ever purged.
	IdempotencyArchiveTenants  []string
	IdempotencyArchiveInterval time.Duration
	IdempotencyArchiveAge      time.Duration
	IdempotencyArchiveBatch    int
	// ServicePrincipalID is BANKREC_SERVICE_PRINCIPAL_ID: the identity this service presents to financial-close-svc when it
	// consumes a period reperform grant. financial-close-svc must authorize it for PERIOD_REPERFORM_GRANT_CONSUME.
	ServicePrincipalID string

	// LegacyCompleteMode is BANKREC_LEGACY_COMPLETE_MODE (BR-17i / BR-06, CTO directive D6.2): how the legacy
	// POST .../statements/{date}/complete behaves. "allow" (default) is today's behaviour; "guarded" refuses it for an
	// account-day that has a live reconciliation run (no dual-write path); "block" refuses it always and points callers
	// at the run workflow. Default allow until the console owner and Finance Controls sign.
	LegacyCompleteMode string
	// LegacyDeprecationAt is BANKREC_LEGACY_DEPRECATION_AT (RFC 3339): when set, the legacy route answers with the
	// Deprecation header (RFC 9745) and a successor-version link. Unset sends nothing: no date is invented, and no Sunset
	// is ever sent from here.
	LegacyDeprecationAt time.Time

	// OTELExporterEndpoint is where internal/telemetry sends OTLP/HTTP
	// traces (03-microservices.md §3.8's Observability Baseline).
	OTELExporterEndpoint string

	// EventResidencyRegion is the residencyregion every event this service
	// enqueues to the transactional outbox carries (ZS-EVENT-001 §4,
	// required). Set via EVENT_RESIDENCY_REGION, a lower-case code such as
	// "uk" or "eu-west" — same requirement as general-ledger-svc and
	// commercial-account-svc.
	EventResidencyRegion string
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

	// PaymentStatusEventsTopic and ConflictConsumerGroupID are the
	// evidence_conflicts consumer's own inputs — a separate topic (owned
	// by payment-status-svc, not this service) and a separate consumer
	// group so this subscription never collides with anything else
	// reading Topic above.
	PaymentStatusEventsTopic string
	ConflictConsumerGroupID  string
}

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	region := os.Getenv("EVENT_RESIDENCY_REGION")
	if region == "" {
		return nil, errors.New("EVENT_RESIDENCY_REGION is required (e.g. uk, eu-west): every emitted event must carry its residency region")
	}
	bankSide := env("BANK_SIDE_SOURCE", "legacy")
	if bankSide != "legacy" && bankSide != "bnk03" {
		return nil, fmt.Errorf("BANK_SIDE_SOURCE must be \"legacy\" or \"bnk03\", got %q", bankSide)
	}
	legacyMode := env("BANKREC_LEGACY_COMPLETE_MODE", "allow")
	if legacyMode != "allow" && legacyMode != "guarded" && legacyMode != "block" {
		return nil, fmt.Errorf("BANKREC_LEGACY_COMPLETE_MODE must be \"allow\", \"guarded\" or \"block\", got %q", legacyMode)
	}
	var legacyDeprecatedAt time.Time
	if v := os.Getenv("BANKREC_LEGACY_DEPRECATION_AT"); v != "" {
		parsed, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return nil, fmt.Errorf("BANKREC_LEGACY_DEPRECATION_AT must be an RFC 3339 time, got %q", v)
		}
		legacyDeprecatedAt = parsed.UTC()
	}
	return &Config{
		Env: env("ENV", "local"),
		// 8102: 8080-8099 are already taken by every other service built so
		// far (accounts-payable-svc claimed 8099) — see services/README.md.
		Port: envInt("PORT", 8102),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "bank_reconciliation"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
		},
		Kafka: KafkaConfig{
			Brokers:                  strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID:                  env("KAFKA_GROUP_ID", "bank-reconciliation-svc"),
			Topic:                    env("KAFKA_EVENTS_TOPIC", "zoiko.bank-reconciliation.events"),
			PaymentStatusEventsTopic: env("PAYMENT_STATUS_EVENTS_TOPIC", "zoiko.payment-status.events"),
			ConflictConsumerGroupID:  env("CONFLICT_CONSUMER_GROUP_ID", "bank-reconciliation-svc-evidence-conflicts"),
		},
		AuthZServiceURL:            env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		AuthzMTLSEnabled:           env("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:               env("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL:   env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		LedgerServiceURL:           env("LEDGER_SERVICE_URL", "http://general-ledger-svc:8098"),
		TreasuryServiceURL:         env("TREASURY_SERVICE_URL", "http://treasury-svc:8103"),
		PaymentStatusServiceURL:    env("PAYMENT_STATUS_SERVICE_URL", "http://payment-status-svc:8163"),
		BankSideSource:             bankSide,
		BankingConnectorURL:        env("BANKING_CONNECTOR_URL", "http://banking-connector-svc:8145"),
		CloseServiceURL:            env("CLOSE_SERVICE_URL", "http://financial-close-svc:8104"),
		FinancialControlURL:        env("FINANCIAL_CONTROL_SERVICE_URL", "http://financial-control-svc:8171"),
		MatchingEnginePrincipalID:  env("MATCHING_ENGINE_PRINCIPAL_ID", "service:bank-reconciliation-svc:matching-engine"),
		RequireCertFingerprint:     env("BANKREC_REQUIRE_CERT_FINGERPRINT", "false") == "true",
		GovernedSupersede:          env("BANKREC_RUN_SUPERSEDE_GOVERNED", "false") == "true",
		MatchingEngine:             env("BANKREC_MATCHING_ENGINE", "false") == "true",
		RequirePredecessorChain:    env("BANKREC_REQUIRE_PREDECESSOR_CHAIN", "false") == "true",
		IdempotencyArchiveLookup:   env("BANKREC_IDEMPOTENCY_ARCHIVE_LOOKUP", "false") == "true",
		IdempotencyAdmin:           env("BANKREC_IDEMPOTENCY_ADMIN", "false") == "true",
		IdempotencyArchiveTenants:  splitList(env("BANKREC_IDEMPOTENCY_ARCHIVE_TENANTS", "")),
		IdempotencyArchiveInterval: envDuration("BANKREC_IDEMPOTENCY_ARCHIVE_INTERVAL", 24*time.Hour),
		IdempotencyArchiveAge:      envDuration("BANKREC_IDEMPOTENCY_ARCHIVE_AGE", 720*time.Hour),
		IdempotencyArchiveBatch:    envInt("BANKREC_IDEMPOTENCY_ARCHIVE_BATCH", 1000),
		ServicePrincipalID:         env("BANKREC_SERVICE_PRINCIPAL_ID", "bank-reconciliation-svc"),
		LegacyCompleteMode:         legacyMode,
		LegacyDeprecationAt:        legacyDeprecatedAt,
		OTELExporterEndpoint:       env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),
		EventResidencyRegion:       region,
	}, nil
}

// splitList parses a comma-separated list, dropping blanks.
func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envDuration(key string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(key)); err == nil && d > 0 {
		return d
	}
	return def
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
