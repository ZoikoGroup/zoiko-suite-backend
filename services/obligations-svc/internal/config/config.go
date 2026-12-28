package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds all runtime configuration for obligations-svc.
//
// AuthZServiceURL exists now. It used not to, under this comment:
//
//	"No AuthZServiceURL field: admin writes do not call Authorization Service
//	 yet — it doesn't exist. Deliberate, documented deferral matching
//	 policy-svc's and governance-decision-log-svc's precedent."
//
// Both halves of that had gone stale. authorization-svc is live on :8089 and
// fifteen other services call it, and both services cited as precedent have
// since been wired to it. What the deferral actually left behind was an open
// write surface on a statutory compliance register: anything that could reach
// the port could raise an obligation, close one, or file against one.
type Config struct {
	// EventResidencyRegion (EVENT_RESIDENCY_REGION) is the authoritative regional data-bearing context stamped on
	// every event (ZS-EVENT-001 section 4). Required.
	EventResidencyRegion string
	// Tier is the kind of environment the allow-listed ENVIRONMENT (or ENV) names (see tier.go).
	Tier Tier
	Port int

	// SplitActionsEnforced is LEGAL_SPLIT_ACTIONS_ENFORCED (ZS-LEG-DEC-083 E5). Unset or false: each split route enforces its
	// legacy action as before. true: it enforces the distinct action instead (never both, never either). Any other value
	// refuses startup.
	SplitActionsEnforced bool

	// EventStrictPayload is EVENT_STRICT_PAYLOAD (directive A10). Unset or false: a malformed legal event is only reported in the
	// log and still delivered. true: it is not delivered and its outbox row is parked (status FAILED, MALFORMED_EVENT) for the
	// governed redrive. Any other value refuses startup.
	EventStrictPayload bool

	DB DBConfig

	Kafka KafkaConfig

	// JurisdictionRulesURL is the base URL of jurisdiction-rules-svc. Called
	// synchronously on obligation creation to validate jurisdiction_id
	// (critical constraint: every obligation must be jurisdiction-bound) —
	// see internal/jurisdiction.HTTPValidator.
	JurisdictionRulesURL string

	// AuthZServiceURL is authorization-svc's base URL. Every mutation is
	// gated through it, fail-closed.
	AuthZServiceURL string

	// TenantRegistryURL is tenant-entity-registry-svc's base URL. Every legal
	// entity a write names is confirmed there (exists, and in the caller's
	// tenant), fail-closed. Empty disables the check, which only ENV
	// local/dev/test allows.
	TenantRegistryURL string

	// FilingTrackerURL is filing-tracker-svc's base URL: the LEG-10 permits register read by licence deadline
	// evaluations. Empty leaves that connector NOT_CONFIGURED (no deadline is certified).
	FilingTrackerURL string

	// EvidenceRequirementsURL is evidence-requirements-svc's base URL. Called
	// before CLOSED transition to verify evidence sufficiency (Doc 03 §8.6).
	// Empty disables the check, which only ENV local/dev/test allows.
	EvidenceRequirementsURL string

	// PolicyServiceURL is policy-svc's base URL. A control is confirmed there
	// before an obligation is linked to it (000018). Empty refuses every link.
	PolicyServiceURL string

	// OTELExporterEndpoint is where internal/telemetry sends OTLP/HTTP
	// traces (03-microservices.md §3.8's Observability Baseline).
	OTELExporterEndpoint string

	// WorkflowURL is workflow-svc's base URL: waiver / not-applicable
	// approvals are verified there and escalation cases are opened there
	// (R-001 WFC-05, OB-S10/OB-S11). Empty refuses every waiver and leaves
	// case requests queued in the outbox; only local/dev allows it.
	WorkflowURL string

	// CalendarTopic carries jurisdiction-rules-svc's calendar events
	// (business-calendar.updated, jurisdiction.calendar.changed); a published
	// correction recalculates the clocks on the older version (OB-S8). Empty
	// disables the consumer.
	CalendarTopic string

	// RegisterFeedTopics are the register services' event topics (zoiko.filing-tracker.events, zoiko.contract.events,
	// zoiko.corporate-actions.events) the LEG-12 register feed consumes, comma separated. Empty disables the feed:
	// register events then never reach the calendar.
	RegisterFeedTopics []string

	// ClockSweepInterval is how often the clock sweep persists computed
	// moves and fires due milestones. Reads never wait for it (R-INV-26).
	ClockSweepIntervalSeconds int

	// ServicePrincipal is the principal system workers act as (calendar
	// recalculation, escalation case relay); it needs the grants those calls
	// check, by migration (rule R5).
	ServicePrincipal string

	// Decision capture (DL-5, 25 Nov 2026): evaluate and waive decisions are
	// queued in decision_log_outbox (000017) and relayed to
	// governance-decision-log-svc (GOVERNANCE_DECISION_LOG_MTLS_URL) as
	// LedgerPrincipalID with this service's own workload certificate. An
	// empty URL leaves records waiting; an empty principal queues nothing.
	DecisionLogMTLSURL       string
	LedgerPrincipalID        string
	MTLSManagementServiceURL string
	MTLSBootstrapTokenPath   string
	LedgerRelayIntervalMS    int
	// LedgerRelayMaxPerSecond caps deliveries (decisionledger.SetMaxPerSecond).
	LedgerRelayMaxPerSecond int
	LedgerRetentionHours    int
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

// KafkaConfig mirrors identity-context-svc's, tenant-entity-registry-svc's,
// and policy-svc's shape exactly. GroupID is unused today (this service
// only produces), kept for shape consistency with the rest of the platform.
type KafkaConfig struct {
	Brokers []string
	GroupID string
	Topic   string
}

// Load reads configuration from environment variables.
func Load() (*Config, error) {
	region := os.Getenv("EVENT_RESIDENCY_REGION")
	if region == "" {
		return nil, fmt.Errorf("EVENT_RESIDENCY_REGION is required")
	}
	// The environment is explicit and allow-listed. Unset or unknown refuses startup; it is never read as local.
	tier, err := ResolveTier(os.Getenv)
	if err != nil {
		return nil, err
	}
	split, err := parseStrictBool("LEGAL_SPLIT_ACTIONS_ENFORCED", os.Getenv("LEGAL_SPLIT_ACTIONS_ENFORCED"))
	if err != nil {
		return nil, err
	}
	strict, err := parseStrictBool("EVENT_STRICT_PAYLOAD", os.Getenv("EVENT_STRICT_PAYLOAD"))
	if err != nil {
		return nil, err
	}
	return &Config{
		SplitActionsEnforced: split,
		EventStrictPayload:   strict,
		EventResidencyRegion: region,
		Tier:                 tier,
		// 8088: 8080-8087 are already taken by every other Phase 1 service
		// built so far — secret-vault-integration-svc claimed 8087 while this
		// service was in flight on a separate branch — see services/README.md.
		Port: envInt("PORT", 8088),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "obligations"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
		},
		Kafka: KafkaConfig{
			Brokers: strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID: env("KAFKA_GROUP_ID", "obligations-svc"),
			Topic:   env("KAFKA_EVENTS_TOPIC", "zoiko.obligations.events"),
		},
		JurisdictionRulesURL:      env("JURISDICTION_RULES_URL", "http://jurisdiction-rules-svc:8082"),
		AuthZServiceURL:           env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		FilingTrackerURL:          os.Getenv("FILING_TRACKER_URL"),
		TenantRegistryURL:         os.Getenv("TENANT_REGISTRY_URL"),
		EvidenceRequirementsURL:   os.Getenv("EVIDENCE_REQUIREMENTS_URL"),
		PolicyServiceURL:          os.Getenv("POLICY_SERVICE_URL"),
		OTELExporterEndpoint:      env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),
		WorkflowURL:               os.Getenv("WORKFLOW_SERVICE_URL"),
		CalendarTopic:             os.Getenv("KAFKA_CALENDAR_TOPIC"),
		RegisterFeedTopics:        splitList(os.Getenv("KAFKA_REGISTER_TOPICS")),
		ClockSweepIntervalSeconds: envInt("CLOCK_SWEEP_INTERVAL_SECONDS", 60),
		ServicePrincipal:          env("SERVICE_PRINCIPAL_ID", "svc-obligations"),
		DecisionLogMTLSURL:        env("GOVERNANCE_DECISION_LOG_MTLS_URL", ""),
		LedgerPrincipalID:         env("LEDGER_PRINCIPAL_ID", "svc-obligations"),
		MTLSManagementServiceURL:  env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		MTLSBootstrapTokenPath:    env("MTLS_BOOTSTRAP_TOKEN_PATH", ""),
		LedgerRelayIntervalMS:     envInt("LEDGER_RELAY_INTERVAL_MS", 2000),
		LedgerRelayMaxPerSecond:   envInt("LEDGER_RELAY_MAX_PER_SECOND", 20),
		LedgerRetentionHours:      envInt("LEDGER_RETENTION_HOURS", 168),
	}, nil
}

// LocalEnv reports whether the environment is a developer tier (local, dev, development, test), where a dependency
// may be left unconfigured.
func (c *Config) LocalEnv() bool { return c.Tier == TierDeveloper }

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

// splitList splits a comma-separated list, dropping blanks.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseStrictBool accepts only "", "true" or "false" ("" is false); anything else refuses startup.
func parseStrictBool(name, v string) (bool, error) {
	switch v {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, fmt.Errorf("%s must be exactly true or false (or unset), got %q", name, v)
}
