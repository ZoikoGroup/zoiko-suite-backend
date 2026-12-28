package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"zoiko.io/corporate-actions-svc/internal/callbackauth"
)

type Config struct {
	// EventResidencyRegion (EVENT_RESIDENCY_REGION) is the authoritative regional data-bearing context stamped on
	// every event (ZS-EVENT-001 section 4). Required.
	EventResidencyRegion string
	// Tier is the kind of environment the allow-listed ENVIRONMENT names (see tier.go).
	Tier                 Tier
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
	// RegistryCallbackKeys (REGISTRY_CALLBACK_KEYS, "id=secret,id2=secret2") is the keyring that authenticates registry
	// callbacks (HMAC-SHA256 over a canonical string, see internal/callbackauth). Two or more active keys allow rotation.
	// RegistryCallbackRetiredKeys (REGISTRY_CALLBACK_RETIRED_KEYS, ids) are refused even if still present above.
	// RegistryCallbackAudience (REGISTRY_CALLBACK_AUDIENCE) is the audience every callback must be signed for.
	// None has a default: unset, the callback endpoint refuses every callback (503 CALLBACK_NOT_CONFIGURED).
	// RegistryCallbackMaxSkew (REGISTRY_CALLBACK_MAX_SKEW, Go duration, default 5m, max 1h) is the timestamp window either
	// side of now; RegistryCallbackNonceTTL (REGISTRY_CALLBACK_NONCE_TTL, default 15m) must be at least twice the skew.
	RegistryCallbackKeys        []callbackauth.Key
	RegistryCallbackRetiredKeys []string
	RegistryCallbackAudience    string
	RegistryCallbackMaxSkew     time.Duration
	RegistryCallbackNonceTTL    time.Duration
	// RegistryCallbackWorkloads (REGISTRY_CALLBACK_WORKLOADS) is the allow-list of workload ids that may make a registry
	// callback (comma-separated; trimmed, de-duplicated). No default: empty or unset, every callback is refused (503)
	// even when the secret is set.
	RegistryCallbackWorkloads []string

	// CapTableGate is the L20 cap-table certification gate (see cap_table_gate.go). Default: shadow mode.
	CapTableGate CapTableGate

	// SplitActionsEnforced is LEGAL_SPLIT_ACTIONS_ENFORCED (directive E5): false/unset = legacy actions; true = the distinct
	// actions instead (never both). Any other value refuses startup.
	SplitActionsEnforced bool
	// EventStrictPayload (EVENT_STRICT_PAYLOAD, directive A10): false (default) only reports a malformed legal event in the
	// log; true refuses to deliver it and quarantines its outbox row as MALFORMED_EVENT.
	EventStrictPayload bool
	// ContainmentReviewDueSoonWindow (CONTAINMENT_REVIEW_DUE_SOON_WINDOW, directive F6): how long before its review deadline an
	// ENGAGED containment switch raises a review-due-soon alert. 0 = alert disabled. The default is a PROPOSAL, not an approved value.
	ContainmentReviewDueSoonWindow time.Duration
	// ContainmentReviewOverdueRepeatInterval (CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL, Q7): re-announce a switch that stays past its
	// review deadline once per elapsed interval (1h..30d). 0 (unset, no default) = announce once. Alerts only; never changes a switch.
	ContainmentReviewOverdueRepeatInterval time.Duration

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
	workloads, err := ParseWorkloadAllowList(os.Getenv("REGISTRY_CALLBACK_WORKLOADS"))
	if err != nil {
		return nil, fmt.Errorf("REGISTRY_CALLBACK_WORKLOADS: %w", err)
	}
	keys, err := callbackauth.ParseKeyring(os.Getenv("REGISTRY_CALLBACK_KEYS"))
	if err != nil {
		return nil, fmt.Errorf("REGISTRY_CALLBACK_KEYS: %w", err)
	}
	retired, err := ParseWorkloadAllowList(os.Getenv("REGISTRY_CALLBACK_RETIRED_KEYS"))
	if err != nil {
		return nil, fmt.Errorf("REGISTRY_CALLBACK_RETIRED_KEYS: %w", err)
	}
	skew, err := parseDuration("REGISTRY_CALLBACK_MAX_SKEW")
	if err != nil {
		return nil, err
	}
	nonceTTL, err := parseDuration("REGISTRY_CALLBACK_NONCE_TTL")
	if err != nil {
		return nil, err
	}
	// Validate the policy now so a bad combination fails startup rather than a callback.
	if _, err := callbackauth.New(keys, retired, os.Getenv("REGISTRY_CALLBACK_AUDIENCE"), skew, nonceTTL); err != nil {
		return nil, fmt.Errorf("registry callback configuration: %w", err)
	}
	capGate, err := loadCapTableGate()
	if err != nil {
		return nil, err
	}
	// The environment is explicit and allow-listed. Unset or unknown refuses startup; it is never read as local.
	tier, err := ResolveTier(os.Getenv)
	if err != nil {
		return nil, err
	}
	if err := capGate.CheckTier(tier); err != nil {
		return nil, err
	}
	splitActions, err := ParseStrictBool("LEGAL_SPLIT_ACTIONS_ENFORCED", os.Getenv("LEGAL_SPLIT_ACTIONS_ENFORCED"))
	if err != nil {
		return nil, err
	}
	strict, err := ParseStrictBool("EVENT_STRICT_PAYLOAD", os.Getenv("EVENT_STRICT_PAYLOAD"))
	if err != nil {
		return nil, err
	}
	dueSoon, err := ParseReviewDueSoonWindow(os.Getenv("CONTAINMENT_REVIEW_DUE_SOON_WINDOW"))
	if err != nil {
		return nil, err
	}
	overdueRepeat, err := ParseReviewOverdueRepeatInterval(os.Getenv("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL"))
	if err != nil {
		return nil, err
	}
	return &Config{
		ContainmentReviewDueSoonWindow:         dueSoon,
		ContainmentReviewOverdueRepeatInterval: overdueRepeat,
		EventStrictPayload:                     strict,
		SplitActionsEnforced:                   splitActions,
		EventResidencyRegion:                   region,
		Tier:                                   tier,
		Port:                                   port,
		DatabaseURL:                            dbURL,
		KafkaBrokers:                           getEnvOrDefault("KAFKA_BROKERS", "kafka:9092"),
		KafkaEventsTopic:                       getEnvOrDefault("KAFKA_EVENTS_TOPIC", "zoiko.corporate-actions.events"),
		AuthzServiceURL:                        getEnvOrDefault("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		JurisdictionRulesURL:                   getEnvOrDefault("JURISDICTION_RULES_URL", "http://jurisdiction-rules-svc:8081"),
		EvidenceReqURL:                         getEnvOrDefault("EVIDENCE_REQ_URL", "http://evidence-requirements-svc:8130"),
		BoardResolutionsURL:                    getEnvOrDefault("BOARD_RESOLUTIONS_URL", "http://board-resolutions-svc:8122"),
		DocumentVaultURL:                       os.Getenv("DOCUMENT_VAULT_URL"),
		RetentionRegistryURL:                   os.Getenv("RETENTION_REGISTRY_URL"),
		RegistryCallbackKeys:                   keys,
		RegistryCallbackRetiredKeys:            retired,
		RegistryCallbackAudience:               strings.TrimSpace(os.Getenv("REGISTRY_CALLBACK_AUDIENCE")),
		RegistryCallbackMaxSkew:                skew,
		RegistryCallbackNonceTTL:               nonceTTL,

		RegistryCallbackWorkloads: workloads,
		CapTableGate:              capGate,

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

// ParseWorkloadAllowList parses a comma-separated list of workload ids: tokens are trimmed and de-duplicated (first
// occurrence wins). An empty or unset value is an empty list (callbacks stay refused); an empty token inside a
// non-empty value ("a,,b", "a,") is a configuration error, so a typo cannot silently shrink or widen the list.
func ParseWorkloadAllowList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, tok := range strings.Split(raw, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return nil, fmt.Errorf("empty workload id in the list")
		}
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	return out, nil
}

// parseDuration reads a Go duration from the environment; unset is zero (the callbackauth default applies).
func parseDuration(key string) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: must be a positive duration such as 5m", key)
	}
	return d, nil
}

// DefaultReviewDueSoonWindow is the PROPOSED default lead time of the containment review-due-soon alert. It is a proposal by
// the implementer, not a value approved by the legal owners; set CONTAINMENT_REVIEW_DUE_SOON_WINDOW to override it.
const DefaultReviewDueSoonWindow = 24 * time.Hour

// maxReviewDueSoonWindow is the longest a containment switch can live (30 days): a longer window would alert at engagement.
const maxReviewDueSoonWindow = 30 * 24 * time.Hour

// ParseReviewDueSoonWindow reads CONTAINMENT_REVIEW_DUE_SOON_WINDOW: unset = DefaultReviewDueSoonWindow; "0" or "off" =
// disabled; otherwise a positive Go duration (for example "12h") of at most 30 days. Anything else refuses startup.
func ParseReviewDueSoonWindow(raw string) (time.Duration, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "":
		return DefaultReviewDueSoonWindow, nil
	case "0", "off":
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 || d > maxReviewDueSoonWindow {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_DUE_SOON_WINDOW: must be \"off\", \"0\" or a duration between 1ns and 720h (for example 24h), got %q", raw)
	}
	return d, nil
}

// Bounds of CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL.
const (
	MinReviewOverdueRepeatInterval = time.Hour
	MaxReviewOverdueRepeatInterval = 30 * 24 * time.Hour
)

// ParseReviewOverdueRepeatInterval reads CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL (Q7): unset = 0 (a switch is announced once,
// the behaviour before Q7; there is no default interval); otherwise a Go duration of 1h to 720h. Anything else, including a
// zero, negative or out-of-range value, refuses startup.
func ParseReviewOverdueRepeatInterval(raw string) (time.Duration, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < MinReviewOverdueRepeatInterval || d > MaxReviewOverdueRepeatInterval {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL: must be unset or a duration between 1h and 720h (for example 24h), got %q", raw)
	}
	return d, nil
}
