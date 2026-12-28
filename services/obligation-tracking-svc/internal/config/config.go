package config

import (
	"fmt"
	"os"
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
	JurisdictionRulesURL string
	// RetentionRegistryURL and RetentionDisputeRecordClass (RETENTION_REGISTRY_URL, RETENTION_DISPUTE_RECORD_CLASS) wire the
	// legal-hold check on dispute withdrawal (B9). Neither has a default; if either is unset the check reads
	// NOT_CONFIGURED. The record class of a dispute is not defined by the specification.
	RetentionRegistryURL        string
	RetentionDisputeRecordClass string
	// ContractLifecycleURL has no default: unset means the source contract is NOT_CHECKED when an obligation is activated.
	ContractLifecycleURL string
	// RequireEvidence is always true (directive S7): completing an obligation requires COMPLETION evidence.
	// OBLIGATION_REQUIRE_EVIDENCE=false refuses startup.
	RequireEvidence bool
	// SplitActionsEnforced (LEGAL_SPLIT_ACTIONS_ENFORCED, E5): false/unset enforces the legacy broad actions; true enforces the
	// distinct split actions INSTEAD (never both, never either). Any other value refuses startup.
	SplitActionsEnforced bool
	// EventStrictPayload (EVENT_STRICT_PAYLOAD, directive A10): false (default) only reports a malformed legal event in the log;
	// true refuses to deliver it and quarantines its outbox row (reason MALFORMED_EVENT, replayable through the governed redrive).
	EventStrictPayload bool
	// ReviewDueSoonEnabled (CONTAINMENT_REVIEW_DUE_SOON_ENABLED, F6): false (default) emits no review-due-soon alerts. ReviewDueSoonWindow
	// (CONTAINMENT_REVIEW_DUE_SOON_WINDOW, a Go duration) is how long before the review deadline the alert is raised; its default,
	// DefaultReviewDueSoonWindow, is a PROPOSAL, not an approved value.
	ReviewDueSoonEnabled bool
	ReviewDueSoonWindow  time.Duration
	// ReviewOverdueRepeatInterval (CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL, Q7, a Go duration from 1h to 720h): how often the
	// review-overdue alert of a switch that stays overdue is repeated. Zero (unset) is the default and the only default: announce once.
	// Not applicable: there is no default interval. It never releases, restores or changes a switch.
	ReviewOverdueRepeatInterval time.Duration
	// Tier is the explicit, allow-listed kind of environment (see ResolveTier).
	Tier Tier
	// DueSweepInterval is how often ACTIVE obligations that reached their due date are announced as DUE (0 disables).
	DueSweepInterval time.Duration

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
		port = "8121"
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	tier, err := ResolveTier(os.Getenv)
	if err != nil {
		return nil, err
	}
	if err := checkEnforcedGates(os.Getenv); err != nil {
		return nil, err
	}
	split, err := ParseSplitActions(os.Getenv)
	if err != nil {
		return nil, err
	}
	strict, err := ParseStrictPayload(os.Getenv)
	if err != nil {
		return nil, err
	}
	dueSoon, dueSoonWindow, err := ParseReviewDueSoon(os.Getenv)
	if err != nil {
		return nil, err
	}
	overdueRepeat, err := ParseReviewOverdueRepeat(os.Getenv)
	if err != nil {
		return nil, err
	}
	return &Config{
		EventStrictPayload:   strict,
		ReviewDueSoonEnabled: dueSoon,
		ReviewDueSoonWindow:  dueSoonWindow,
		ReviewOverdueRepeatInterval: overdueRepeat,
		SplitActionsEnforced: split,
		Tier:                 tier,
		EventResidencyRegion: region,
		Port:                 port,
		DatabaseURL:          dbURL,
		KafkaBrokers:         getEnvOrDefault("KAFKA_BROKERS", "kafka:9092"),
		KafkaEventsTopic:     getEnvOrDefault("KAFKA_EVENTS_TOPIC", "zoiko.obligation-tracking.events"),
		AuthzServiceURL:      getEnvOrDefault("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		JurisdictionRulesURL: getEnvOrDefault("JURISDICTION_RULES_URL", "http://jurisdiction-rules-svc:8081"),

		ContractLifecycleURL: os.Getenv("CONTRACT_LIFECYCLE_URL"),
		RetentionRegistryURL:        os.Getenv("RETENTION_REGISTRY_URL"),
		RetentionDisputeRecordClass: os.Getenv("RETENTION_DISPUTE_RECORD_CLASS"),
		RequireEvidence:      true,
		DueSweepInterval:     sweepInterval(),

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

// sweepInterval reads OBLIGATION_DUE_SWEEP_INTERVAL (a Go duration, default 1h; "0" disables).
func sweepInterval() time.Duration {
	v := os.Getenv("OBLIGATION_DUE_SWEEP_INTERVAL")
	if v == "" {
		return time.Hour
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return time.Hour
	}
	return d
}

// ParseSplitActions reads LEGAL_SPLIT_ACTIONS_ENFORCED strictly: "", "false" or "true" only (case and spaces are not forgiven).
func ParseSplitActions(getenv func(string) string) (bool, error) {
	switch v := getenv("LEGAL_SPLIT_ACTIONS_ENFORCED"); v {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("LEGAL_SPLIT_ACTIONS_ENFORCED=%q: must be unset, \"false\" or \"true\"", v)
	}
}

// ParseStrictPayload reads EVENT_STRICT_PAYLOAD strictly: "", "false" or "true" only (case and spaces are not forgiven).
func ParseStrictPayload(getenv func(string) string) (bool, error) {
	switch v := getenv("EVENT_STRICT_PAYLOAD"); v {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("EVENT_STRICT_PAYLOAD=%q: must be unset, \"false\" or \"true\"", v)
	}
}

// DefaultReviewDueSoonWindow is the PROPOSED lead time of the review-due-soon alert (F6). It is not an approved value: the
// legal owners have not set one. It only applies when the alert is enabled and no window is configured.
const DefaultReviewDueSoonWindow = 72 * time.Hour

// maxReviewDueSoonWindow is the longest containment expiry the service accepts (30 days); a longer window would alert
// every switch from the moment it is engaged.
const maxReviewDueSoonWindow = 30 * 24 * time.Hour

// ParseReviewDueSoon reads CONTAINMENT_REVIEW_DUE_SOON_ENABLED ("", "false" or "true" only) and
// CONTAINMENT_REVIEW_DUE_SOON_WINDOW (a positive Go duration up to 720h; unset means DefaultReviewDueSoonWindow). A bad value
// refuses startup; it is never read as the default.
func ParseReviewDueSoon(getenv func(string) string) (enabled bool, window time.Duration, err error) {
	switch v := getenv("CONTAINMENT_REVIEW_DUE_SOON_ENABLED"); v {
	case "", "false":
	case "true":
		enabled = true
	default:
		return false, 0, fmt.Errorf("CONTAINMENT_REVIEW_DUE_SOON_ENABLED=%q: must be unset, \"false\" or \"true\"", v)
	}
	window = DefaultReviewDueSoonWindow
	if v := getenv("CONTAINMENT_REVIEW_DUE_SOON_WINDOW"); v != "" {
		d, perr := time.ParseDuration(v)
		if perr != nil || d <= 0 || d > maxReviewDueSoonWindow {
			return false, 0, fmt.Errorf("CONTAINMENT_REVIEW_DUE_SOON_WINDOW=%q: must be a positive duration of at most 720h", v)
		}
		window = d
	}
	return enabled, window, nil
}

// Bounds of CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL (Q7).
const (
	minReviewOverdueRepeat = time.Hour
	maxReviewOverdueRepeat = 30 * 24 * time.Hour
)

// ParseReviewOverdueRepeat reads CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL: a Go duration from 1h to 720h. Unset (or empty)
// returns 0, which keeps the current behaviour (a review-overdue alert is announced once per switch); there is no default
// interval. A value that is set but invalid or out of bounds refuses startup; it is never read as unset.
func ParseReviewOverdueRepeat(getenv func(string) string) (time.Duration, error) {
	v := getenv("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL")
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < minReviewOverdueRepeat || d > maxReviewOverdueRepeat {
		return 0, fmt.Errorf("CONTAINMENT_REVIEW_OVERDUE_REPEAT_INTERVAL=%q: must be a duration from 1h to 720h, or unset to announce once", v)
	}
	return d, nil
}
