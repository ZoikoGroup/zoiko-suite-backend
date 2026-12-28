package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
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
	GovernanceLogURL     string
	// Tier is the explicit, allow-listed kind of environment the service runs in (see ResolveTier).
	Tier Tier
	// EventStrictPayload (EVENT_STRICT_PAYLOAD, directive A10): false (default) only reports a malformed legal event in the
	// log; true refuses to deliver it and quarantines its outbox row (MALFORMED_EVENT).
	EventStrictPayload bool
	// ReviewDueSoon configures the F6 containment review-due-soon alert (default off; see review_due_soon.go).
	ReviewDueSoon ReviewDueSoon
	// ReviewOverdueRepeat (Q7) is the repeat interval of the containment review-overdue alert; zero announces once.
	ReviewOverdueRepeat time.Duration

	// AuthzMTLSEnabled/AuthzMTLSURL wire this service into the material-path
	// mTLS pilot (see authorization-svc/internal/mtls's doc comment).
	// Disabled by default — AuthzServiceURL (plain HTTP) keeps being used
	// unless explicitly turned on.
	AuthzMTLSEnabled         bool
	AuthzMTLSURL             string
	MTLSManagementServiceURL string

	// GovernanceLogMTLSURL, when set, is governance-decision-log-svc's mTLS
	// listener (https://governance-decision-log-svc:8450). Decision reads then
	// present this service's workload certificate, provisioned with its own
	// bootstrap token (MTLS_BOOTSTRAP_TOKEN_PATH), and read as
	// GovernanceLogPrincipalID (D2-2.F07). Empty keeps the plain
	// GovernanceLogURL, which a decision log in IDENTITY_VERIFY=require refuses.
	GovernanceLogMTLSURL     string
	GovernanceLogPrincipalID string
	MTLSBootstrapTokenPath   string

	// SignerRequireAuthorityLimit makes the execution gate refuse a signatory who
	// has no applicable authority limit, instead of passing them on the strength
	// of CONTRACT_SIGN alone. Always true (Round 2 Q13): a signatory is not authorized by the
	// absence of a limit, and CONTRACT_SIGNER_REQUIRE_AUTHORITY_LIMIT=false refuses startup.
	SignerRequireAuthorityLimit bool

	// ESignatureServiceURL is esignature-integration-svc, read for the
	// signature_completed gate check.
	ESignatureServiceURL string
	// ObligationServiceURL is obligation-tracking-svc, read for the commercial
	// register's delivery axis.
	ObligationServiceURL string
	// PurchaseOrderServiceURL is purchase-order-svc, read for the commercial
	// register's supplier axis (orders, receipt and invoice progress).
	PurchaseOrderServiceURL string
	// RetentionRegistryURL is retention-registry-svc, which creates the draft holds a matter requests.
	RetentionRegistryURL string
	// ClauseTemplateURL is clause-template-svc, asked about a clause when a contract is linked to it. Unset means
	// clause links are stored NOT_CHECKED.
	ClauseTemplateURL string
	// RequireCompletedSignature makes that check block execution. Always true (Round 2 Q13): with no provider adapter
	// no envelope can reach SIGNED, so verified execution stays blocked rather than being waved through.
	// CONTRACT_REQUIRE_COMPLETED_SIGNATURE=false refuses startup.
	RequireApprovedVariation  bool
	// RequireExpectedVersion (REQUIRE_EXPECTED_VERSION) makes expected_version / X-Expected-Version MANDATORY on the
	// protected mutations of existing aggregates: a missing one is refused with 428 expected_version_required. OFF by
	// default so existing clients keep working until they send it; a stale version is 409 version_conflict either way.
	RequireExpectedVersion bool
	// RequireAuthorityProfile (REQUIRE_AUTHORITY_PROFILE) refuses execution of a contract that no APPROVED signing
	// authority profile covers. Always true (Round 2 Q13); REQUIRE_AUTHORITY_PROFILE=false refuses startup.
	RequireAuthorityProfile bool
	RequireCompletedSignature bool

	// EvidenceManifestURL is evidence-manifest-svc (EVIDENCE_MANIFEST_URL). Unset means the evidence_manifest gate
	// checks report NOT_CONFIGURED.
	EvidenceManifestURL string
	// RequireContractEvidenceManifest (CONTRACT_REQUIRE_EVIDENCE_MANIFEST) makes the evidence_manifest check block
	// contract execution; RequireMatterEvidenceManifest (MATTER_REQUIRE_EVIDENCE_MANIFEST) makes it block archiving a
	// legal matter. OFF by default, so existing flows keep working and the check is only reported (advisory).
	RequireContractEvidenceManifest bool
	RequireMatterEvidenceManifest   bool
	// DocumentVaultURL is document-vault-svc (DOCUMENT_VAULT_URL), read to verify a document_vault_id. Unset means
	// the reference is recorded NOT_CHECKED.
	DocumentVaultURL string

	// Relay tunes the transactional outbox relay (OUTBOX_RELAY_*; ZS-LEG-DEC-055 P6).
	Relay RelaySettings
	// PackLookupURL (PACK_LOOKUP_URL) is the jurisdiction-rules-svc base URL used to verify the pack an IP review pack
	// constraint cites (S10). Unset means NOT_CONFIGURED, which REFUSES certification; there is deliberately no default.
	PackLookupURL string

	// BoardResolutionsURL (BOARD_RESOLUTIONS_URL) is board-resolutions-svc, the owner of board resolutions, read to
	// verify a board resolution a signing authority profile depends on (D11). Unset means NOT_CONFIGURED; no default.
	BoardResolutionsURL string
	// RequireVerifiedBoardResolution (REQUIRE_VERIFIED_BOARD_RESOLUTION, default false = shadow mode): false records the
	// verification result and still accepts the stated reference; true refuses execution with 422
	// board_resolution_unverified unless the resolution is VERIFIED. Live reliance needs true.
	RequireVerifiedBoardResolution bool

	// MatterCloseBlockers is what refuses closing a legal matter: LEGAL_MATTER_CLOSE_BLOCKERS, a list of
	// deadlines, holds, workstreams, or none. Unset keeps deadlines; holds always block.
	MatterCloseBlockers domain.CloseBlockers
}

func Load() (*Config, error) {
	region := os.Getenv("EVENT_RESIDENCY_REGION")
	if region == "" {
		return nil, fmt.Errorf("EVENT_RESIDENCY_REGION is required")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8119"
	}
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	closeBlockers, err := domain.ParseCloseBlockers(os.Getenv("LEGAL_MATTER_CLOSE_BLOCKERS"))
	if err != nil {
		return nil, err
	}
	tier, err := ResolveTier(os.Getenv)
	if err != nil {
		return nil, err
	}
	// The decision log is read over the mTLS URL when one is set, else over GOVERNANCE_LOG_URL. Outside a developer
	// environment the link that is actually used must be set explicitly (no default) and must be https.
	govEnv, govURL := "GOVERNANCE_LOG_MTLS_URL", os.Getenv("GOVERNANCE_LOG_MTLS_URL")
	if govURL == "" {
		govEnv, govURL = "GOVERNANCE_LOG_URL", os.Getenv("GOVERNANCE_LOG_URL")
	}
	if err := CheckInternalLinks(tier, os.Getenv(RetiredPlaintextOverride) != "",
		Link{Env: "ESIGNATURE_SERVICE_URL", URL: getEnvOrDefault("ESIGNATURE_SERVICE_URL", "http://esignature-integration-svc:8148")},
		Link{Env: govEnv, URL: govURL, Required: true},
	); err != nil {
		return nil, err
	}
	if _, err := parseRequireAuthorityProfile(os.Getenv("REQUIRE_AUTHORITY_PROFILE")); err != nil {
		return nil, err
	}
	requireBoardRes, err := parseBoolFlag("REQUIRE_VERIFIED_BOARD_RESOLUTION", os.Getenv("REQUIRE_VERIFIED_BOARD_RESOLUTION"))
	if err != nil {
		return nil, err
	}
	dueSoon, err := loadReviewDueSoon()
	if err != nil {
		return nil, err
	}
	overdueRepeat, err := loadReviewOverdueRepeat()
	if err != nil {
		return nil, err
	}
	strictPayload, err := parseBoolFlag("EVENT_STRICT_PAYLOAD", os.Getenv("EVENT_STRICT_PAYLOAD"))
	if err != nil {
		return nil, err
	}
	relay, err := RelaySettingsFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	// Round 2 Q13: these four gates are always on; a disabling value refuses startup.
	if err := checkEnforcedGates(os.Getenv); err != nil {
		return nil, err
	}
	return &Config{
		Tier:                 tier,
		EventStrictPayload:   strictPayload,
		ReviewDueSoon:        dueSoon,
		ReviewOverdueRepeat:  overdueRepeat,
		Relay:                relay,
		PackLookupURL:        strings.TrimSpace(os.Getenv("PACK_LOOKUP_URL")),
		BoardResolutionsURL:  strings.TrimSpace(os.Getenv("BOARD_RESOLUTIONS_URL")),

		RequireVerifiedBoardResolution: requireBoardRes,
		EventResidencyRegion: region,
		MatterCloseBlockers: closeBlockers,
		Port:                 port,
		DatabaseURL:          dbURL,
		KafkaBrokers:         getEnvOrDefault("KAFKA_BROKERS", "kafka:9092"),
		KafkaEventsTopic:     getEnvOrDefault("KAFKA_EVENTS_TOPIC", "zoiko.contract.events"),
		AuthzServiceURL:      getEnvOrDefault("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		JurisdictionRulesURL: getEnvOrDefault("JURISDICTION_RULES_URL", "http://jurisdiction-rules-svc:8081"),
		GovernanceLogURL:     getEnvOrDefault("GOVERNANCE_LOG_URL", "http://governance-svc:8083"),

		AuthzMTLSEnabled:         getEnvOrDefault("AUTHZ_MTLS_ENABLED", "false") == "true",
		AuthzMTLSURL:             getEnvOrDefault("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: getEnvOrDefault("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),

		GovernanceLogMTLSURL:     os.Getenv("GOVERNANCE_LOG_MTLS_URL"),
		GovernanceLogPrincipalID: getEnvOrDefault("GOVERNANCE_LOG_PRINCIPAL_ID", "svc-contract-lifecycle"),
		MTLSBootstrapTokenPath:   os.Getenv("MTLS_BOOTSTRAP_TOKEN_PATH"),

		SignerRequireAuthorityLimit: true,

		ESignatureServiceURL:      getEnvOrDefault("ESIGNATURE_SERVICE_URL", "http://esignature-integration-svc:8148"),
		ObligationServiceURL:      getEnvOrDefault("OBLIGATION_SERVICE_URL", "http://obligation-tracking-svc:8121"),
		PurchaseOrderServiceURL:   getEnvOrDefault("PURCHASE_ORDER_SERVICE_URL", "http://purchase-order-svc:8129"),
		RetentionRegistryURL:      getEnvOrDefault("RETENTION_REGISTRY_URL", "http://retention-registry-svc:8148"),
		ClauseTemplateURL:         os.Getenv("CLAUSE_TEMPLATE_URL"),
		RequireApprovedVariation:  true,
		RequireCompletedSignature: true,
		RequireExpectedVersion:    getEnvOrDefault("REQUIRE_EXPECTED_VERSION", "false") == "true",
		RequireAuthorityProfile:   true,

		EvidenceManifestURL:             os.Getenv("EVIDENCE_MANIFEST_URL"),
		RequireContractEvidenceManifest: true,
		RequireMatterEvidenceManifest:   true,
		DocumentVaultURL:                os.Getenv("DOCUMENT_VAULT_URL"),
	}, nil
}

// parseRequireAuthorityProfile reads REQUIRE_AUTHORITY_PROFILE: unset or blank is false; only "true" or "false" are accepted.
func parseRequireAuthorityProfile(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, fmt.Errorf("REQUIRE_AUTHORITY_PROFILE must be \"true\" or \"false\", got %q", raw)
}

// parseBoolFlag reads a release flag: unset or blank is false; only "true" or "false" are accepted.
func parseBoolFlag(name, raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, fmt.Errorf("%s must be \"true\" or \"false\", got %q", name, raw)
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
