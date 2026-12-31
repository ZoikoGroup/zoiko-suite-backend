package config

import (
	"fmt"
	"os"
	"strings"
)

type Config struct {
	// RequireExpectedVersion (REQUIRE_EXPECTED_VERSION) makes expected_version / X-Expected-Version mandatory on every
	// versioned command (428 expected_version_required without it). Unset or blank is false; any value other than
	// "true" or "false" refuses startup, so a typo cannot silently leave the guard off.
	RequireExpectedVersion bool
	// EventResidencyRegion (EVENT_RESIDENCY_REGION) is the authoritative regional data-bearing context stamped on
	// every event (ZS-EVENT-001 section 4). Required.
	EventResidencyRegion string
	// Tier is the kind of environment the allow-listed ENVIRONMENT names (see tier.go).
	Tier                 Tier
	// RequireRegisterReferencedEntitlement (REQUIRE_REGISTER_REFERENCED_ENTITLEMENT, L19) makes opening voting refuse an
	// entitlement snapshot that is only ASSERTED by a caller: the snapshot must reference a successful register read of
	// the same legal entity (code register_snapshot_required). Unset or blank is false; any value other than "true" or
	// "false" refuses startup. Set it where the entities that vote have a register; the weights and voting rules
	// themselves are only ever the Company Secretary's approved policy, never defaults of this service.
	RequireRegisterReferencedEntitlement bool
	// EventStrictPayload (EVENT_STRICT_PAYLOAD, directive A10): false (default) only reports a malformed legal event in the
	// log; true refuses to deliver it and quarantines its outbox row.
	EventStrictPayload bool
	Port                 string
	DatabaseURL          string
	KafkaBrokers         []string
	KafkaEventsTopic     string
	AuthzServiceURL      string
	EvidenceReqURL       string

	// CorporateActionsURL (CORPORATE_ACTIONS_URL) is the base URL of corporate-actions-svc, the director and
	// shareholder registers. Optional and unset by default: when empty, roster-sync answers NOT_CONFIGURED and
	// caller-asserted rosters stay UNVERIFIED exactly as before. When set, roster-sync reads the registers and a
	// failed read is recorded NOT_CHECKED (fail closed).
	CorporateActionsURL string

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
		port = "8122"
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}

	reqEV, err := parseRequireExpectedVersion(os.Getenv("REQUIRE_EXPECTED_VERSION"))
	if err != nil {
		return nil, err
	}
	reqReg, err := parseBoolFlag("REQUIRE_REGISTER_REFERENCED_ENTITLEMENT", os.Getenv("REQUIRE_REGISTER_REFERENCED_ENTITLEMENT"))
	if err != nil {
		return nil, err
	}
	strict, err := parseBoolFlag("EVENT_STRICT_PAYLOAD", os.Getenv("EVENT_STRICT_PAYLOAD"))
	if err != nil {
		return nil, err
	}
	// S6: the environment is explicit and allow-listed. Unset or unknown refuses startup; it is never read as local.
	tier, err := ResolveTier(os.Getenv)
	if err != nil {
		return nil, err
	}

	cfg := &Config{
		RequireExpectedVersion: reqEV,
		EventResidencyRegion: region,
		Tier:                 tier,
		RequireRegisterReferencedEntitlement: reqReg,
		EventStrictPayload:                   strict,
		Port:                 port,
		DatabaseURL:          dbURL,
		KafkaBrokers:         brokers(),
		KafkaEventsTopic:     getEnvOrDefault("KAFKA_EVENTS_TOPIC", "zoiko.board-resolutions.events"),
		AuthzServiceURL:      getEnvOrDefault("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		EvidenceReqURL:       getEnvOrDefault("EVIDENCE_REQ_URL", "http://evidence-requirements-svc:8130"),
		CorporateActionsURL:  strings.TrimSpace(os.Getenv("CORPORATE_ACTIONS_URL")),

		AuthzMTLSEnabled:         getEnvOrDefault("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:             getEnvOrDefault("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: getEnvOrDefault("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
	}

	// JURISDICTION_RULES_URL used to be loaded here, defaulting to
	// jurisdiction-rules-svc:8081 — a port that belongs to
	// tenant-entity-registry-svc, not to jurisdiction-rules-svc (8082). It was
	// never read by anything, so the wrong number sat in config looking
	// authoritative and would have pointed the first caller at the wrong
	// service. Removed rather than corrected: this service does not talk to
	// jurisdiction-rules-svc.

	// Every field above has a default, so without this an ENV=production
	// deployment that forgot to set them would start anyway and authorize
	// against whatever the defaults named.
	if cfg.Tier == TierProtected {
		var problems []string
		if strings.Contains(cfg.DatabaseURL, "sslmode=disable") {
			problems = append(problems, "DATABASE_URL must not use sslmode=disable in production")
		}
		if strings.Contains(cfg.AuthzServiceURL, "localhost") {
			problems = append(problems, "AUTHZ_SERVICE_URL must be a real authorization-svc address")
		}
		if strings.Contains(cfg.EvidenceReqURL, "localhost") {
			problems = append(problems, "EVIDENCE_REQ_URL must be a real evidence-requirements-svc address")
		}
		if strings.Contains(cfg.CorporateActionsURL, "localhost") {
			problems = append(problems, "CORPORATE_ACTIONS_URL must be a real corporate-actions-svc address")
		}
		if len(problems) > 0 {
			return nil, fmt.Errorf("invalid production config: %s", strings.Join(problems, "; "))
		}
	}

	return cfg, nil
}

func (c *Config) DSN() string {
	return c.DatabaseURL
}

// brokers reads KAFKA_BROKERS with LookupEnv rather than a non-empty check, so
// an explicitly empty value can mean "no broker" — getEnvOrDefault substitutes
// the default for an empty string and made that state unreachable.
func brokers() []string {
	v, ok := os.LookupEnv("KAFKA_BROKERS")
	if !ok {
		return []string{"kafka:9092"}
	}
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return strings.Split(v, ",")
}

func getEnvOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}


// parseRequireExpectedVersion reads REQUIRE_EXPECTED_VERSION. Unset or blank is false; only "true" and "false" are
// accepted, so a typo ("True", "1", "ture") refuses startup instead of silently leaving the guard off.
func parseRequireExpectedVersion(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, fmt.Errorf("REQUIRE_EXPECTED_VERSION must be \"true\" or \"false\", got %q", raw)
}

// parseBoolFlag reads a guard flag: unset or blank is false; only "true" and "false" are accepted, so a typo refuses
// startup instead of silently leaving the guard off.
func parseBoolFlag(name, raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, fmt.Errorf("%s must be \"true\" or \"false\", got %q", name, raw)
}
