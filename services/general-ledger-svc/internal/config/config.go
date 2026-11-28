package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration for general-ledger-svc.
type Config struct {
	Env  string
	Port int

	DB DBConfig

	Kafka KafkaConfig

	// EventResidencyRegion is the residencyregion every event this service
	// emits carries (ZS-EVENT-001 §4: required, "authoritative regional
	// data-bearing context"). Deliberately NO default: a wrong region silently
	// stamped on every financial event is worse than refusing to start.
	// EVENT_RESIDENCY_REGION, a lower-case code such as "uk" or "eu-west".
	EventResidencyRegion string

	// AuthZServiceURL is the base URL of authorization-svc. Every mutating
	// journal action (create/validate/post/reverse) is checked against it
	// synchronously before applying — no service self-authorizes (doctrine,
	// 03-microservices.md). Fail-closed: unreachable authorization-svc
	// rejects the action, see internal/authz.HTTPClient.
	AuthZServiceURL string

	// AuthzMTLSEnabled turns on the mTLS pilot for calls to authorization-svc.
	// OFF by default — when false, nothing about the existing authz call
	// changes.
	AuthzMTLSEnabled bool
	// AuthzMTLSURL is authorization-svc's mTLS listener, used only when
	// AuthzMTLSEnabled is true.
	AuthzMTLSURL string
	// MTLSManagementServiceURL is where this service provisions its own
	// client-side mTLS identity, used only when AuthzMTLSEnabled is true.
	MTLSManagementServiceURL string
	// MTLSBootstrapTokenPath (MTLS_BOOTSTRAP_TOKEN_PATH) is the file holding this service's mTLS self-provisioning
	// token (a mounted secret, never an environment value).
	MTLSBootstrapTokenPath string

	// CloseServiceURL is the base URL of financial-close-svc.
	CloseServiceURL string

	// EvidenceRequirementsURL is the base URL of evidence-requirements-svc.
	// Posting is a finalization path and must not skip required evidence.
	EvidenceRequirementsURL string

	// OTELExporterEndpoint is where internal/telemetry sends OTLP/HTTP
	// traces (03-microservices.md §3.8's Observability Baseline).
	OTELExporterEndpoint string

	// PeriodGateMode is the REF-05 posting-gate mode: "off" (default),
	// "shadow" (consult + compare only; never changes any outcome, phase 2) or
	// "enforce" (accounting-period-svc's answer is binding, phase 4).
	PeriodGateMode string
	// AccountingPeriodURL is accounting-period-svc (REF-05).
	AccountingPeriodURL string

	// CurrencyRegistryURL is currency-registry-svc (REF-02): the accounting kernel reads currency precision from it.
	CurrencyRegistryURL string
	// ManualJournalEvidenceThreshold (MANUAL_JOURNAL_EVIDENCE_THRESHOLD, e.g. "10000.00") is the total above which a manual
	// journal must carry evidence before it can be submitted; empty or 0 disables the rule. ManualJournalEvidenceTypes
	// (MANUAL_JOURNAL_EVIDENCE_TYPES, e.g. "OPENING,CLOSING") are the journal types that always need evidence.
	ManualJournalEvidenceThreshold string
	ManualJournalEvidenceTypes     string
	// Balance snapshot signing (ACC-16; internal/signing). SnapshotSigningKeys (SNAPSHOT_SIGNING_KEYS,
	// "kid=source,...") are ECDSA P-256 private keys: a PEM file path mounted from the secret store, or
	// gcpkms://<key version name> (HSM in production). SnapshotSigningActiveKid (SNAPSHOT_SIGNING_ACTIVE_KID) picks the
	// one that signs (default the first); the others, and SnapshotVerifyKeys (SNAPSHOT_VERIFY_KEYS, "kid=public PEM
	// path"), still verify what they signed, so rotation never orphans a snapshot.
	SnapshotSigningKeys      string
	SnapshotSigningActiveKid string
	SnapshotVerifyKeys       string
	// SnapshotRevokedKeys (SNAPSHOT_REVOKED_KEYS, "kid,kid") are compromised or withdrawn keys: what they signed no
	// longer verifies, and none of them signs.
	SnapshotRevokedKeys string
	// SnapshotSigningKey (SNAPSHOT_SIGNING_KEY, at least 32 characters) is the legacy HMAC secret, named by
	// SnapshotSigningKeyID (SNAPSHOT_SIGNING_KEY_ID, default "k1"). It verifies snapshots signed before the asymmetric
	// keys; it signs only with ENV=local and no asymmetric key. Without any signing key the snapshot command refuses.
	SnapshotSigningKey   string
	SnapshotSigningKeyID string
	// PeriodGateShadowTimeout bounds each shadow resolve call.
	PeriodGateShadowTimeout time.Duration
	// PeriodGateEnforceTimeout (PERIOD_GATE_ENFORCE_TIMEOUT, default 2s) bounds each binding resolve call
	// in enforce mode; a call that runs out refuses the posting (503).
	PeriodGateEnforceTimeout time.Duration

	// FXRateSourceMode (FX_RATE_SOURCE_MODE) is the REF-03 exchange-rate cutover mode: "off" (default: the
	// kernel's own rate store only), "shadow" (each resolved rate is also looked up in tenant-entity-registry-svc
	// and compared; never changes a conversion) or "registry" (REF-03 is the only rate source and GL's own store
	// takes no new rates). Anything else fails startup.
	FXRateSourceMode string
	// FXRateRegistryTimeout (FX_RATE_REGISTRY_TIMEOUT, default 2s) bounds one REF-03 read in registry mode; running
	// out refuses the conversion (RATE_SOURCE_UNAVAILABLE).
	FXRateRegistryTimeout time.Duration
	// TenantRegistryURL is tenant-entity-registry-svc, owner of REF-03 exchange rates. TenantRegistryMTLSURL
	// (TENANT_REGISTRY_MTLS_URL) is its mTLS listener: used, when set, with GL's own mTLS identity (provisioned with MTLS_BOOTSTRAP_TOKEN_PATH),
	// because the registry's identity gate refuses unverified callers outside local.
	TenantRegistryURL     string
	TenantRegistryMTLSURL string
	// FXRateShadowTimeout (FX_RATE_SHADOW_TIMEOUT, default 300ms) bounds one shadow comparison.
	FXRateShadowTimeout time.Duration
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
	mode, err := ParsePeriodGateMode(os.Getenv("PERIOD_GATE_MODE"))
	if err != nil {
		return nil, err
	}
	timeout := 300 * time.Millisecond
	if v := strings.TrimSpace(os.Getenv("PERIOD_GATE_SHADOW_TIMEOUT")); v != "" {
		d, perr := time.ParseDuration(v)
		if perr != nil || d <= 0 {
			return nil, fmt.Errorf("PERIOD_GATE_SHADOW_TIMEOUT %q must be a positive duration such as 300ms", v)
		}
		timeout = d
	}
	fxMode, err := ParseFXRateSourceMode(os.Getenv("FX_RATE_SOURCE_MODE"))
	if err != nil {
		return nil, err
	}
	fxTimeout := 300 * time.Millisecond
	if v := strings.TrimSpace(os.Getenv("FX_RATE_SHADOW_TIMEOUT")); v != "" {
		d, perr := time.ParseDuration(v)
		if perr != nil || d <= 0 {
			return nil, fmt.Errorf("FX_RATE_SHADOW_TIMEOUT %q must be a positive duration such as 300ms", v)
		}
		fxTimeout = d
	}
	fxRegistryTimeout := 2 * time.Second
	if v := strings.TrimSpace(os.Getenv("FX_RATE_REGISTRY_TIMEOUT")); v != "" {
		d, perr := time.ParseDuration(v)
		if perr != nil || d <= 0 {
			return nil, fmt.Errorf("FX_RATE_REGISTRY_TIMEOUT %q must be a positive duration such as 2s", v)
		}
		fxRegistryTimeout = d
	}
	enforceTimeout := 2 * time.Second
	if v := strings.TrimSpace(os.Getenv("PERIOD_GATE_ENFORCE_TIMEOUT")); v != "" {
		d, perr := time.ParseDuration(v)
		if perr != nil || d <= 0 {
			return nil, fmt.Errorf("PERIOD_GATE_ENFORCE_TIMEOUT %q must be a positive duration such as 2s", v)
		}
		enforceTimeout = d
	}
	region := os.Getenv("EVENT_RESIDENCY_REGION")
	if region == "" {
		return nil, errors.New("EVENT_RESIDENCY_REGION is required (e.g. uk, eu-west): every emitted event must carry its residency region")
	}
	return &Config{
		EventResidencyRegion: region,
		Env:                  env("ENV", "local"),
		// 8098: 8080-8097 are already taken by every other service built so
		// far (search-indexer-svc claimed 8096, workflow-history-svc claimed
		// 8097 on a sibling in-flight branch) — see services/README.md.
		Port: envInt("PORT", 8098),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "general_ledger"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
		},
		Kafka: KafkaConfig{
			Brokers: strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID: env("KAFKA_GROUP_ID", "general-ledger-svc"),
			Topic:   env("KAFKA_EVENTS_TOPIC", "zoiko.general-ledger.events"),
		},
		AuthZServiceURL:                env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		AuthzMTLSEnabled:               os.Getenv("AUTHZ_MTLS_ENABLED") == "true",
		AuthzMTLSURL:                   env("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL:       env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		MTLSBootstrapTokenPath:         env("MTLS_BOOTSTRAP_TOKEN_PATH", ""),
		CloseServiceURL:                env("CLOSE_SERVICE_URL", "http://financial-close-svc:8104"),
		EvidenceRequirementsURL:        env("EVIDENCE_REQUIREMENTS_URL", "http://evidence-requirements-svc:8130"),
		OTELExporterEndpoint:           env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),
		PeriodGateMode:                 mode,
		AccountingPeriodURL:            env("ACCOUNTING_PERIOD_URL", "http://accounting-period-svc:8174"),
		CurrencyRegistryURL:            env("CURRENCY_REGISTRY_URL", "http://currency-registry-svc:8172"),
		ManualJournalEvidenceThreshold: env("MANUAL_JOURNAL_EVIDENCE_THRESHOLD", ""),
		ManualJournalEvidenceTypes:     env("MANUAL_JOURNAL_EVIDENCE_TYPES", ""),
		SnapshotSigningKeys:            env("SNAPSHOT_SIGNING_KEYS", ""),
		SnapshotSigningActiveKid:       env("SNAPSHOT_SIGNING_ACTIVE_KID", ""),
		SnapshotVerifyKeys:             env("SNAPSHOT_VERIFY_KEYS", ""),
		SnapshotRevokedKeys:            env("SNAPSHOT_REVOKED_KEYS", ""),
		SnapshotSigningKey:             env("SNAPSHOT_SIGNING_KEY", ""),
		SnapshotSigningKeyID:           env("SNAPSHOT_SIGNING_KEY_ID", "k1"),
		PeriodGateShadowTimeout:        timeout,
		PeriodGateEnforceTimeout:       enforceTimeout,
		FXRateSourceMode:               fxMode,
		TenantRegistryURL:              env("TENANT_REGISTRY_URL", "http://tenant-entity-registry-svc:8081"),
		TenantRegistryMTLSURL:          os.Getenv("TENANT_REGISTRY_MTLS_URL"),
		FXRateShadowTimeout:            fxTimeout,
		FXRateRegistryTimeout:          fxRegistryTimeout,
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

// ParseFXRateSourceMode validates FX_RATE_SOURCE_MODE: "off" (also when unset), "shadow" or "registry". A typo
// fails startup rather than being treated as off.
func ParseFXRateSourceMode(raw string) (string, error) {
	switch m := strings.ToLower(strings.TrimSpace(raw)); m {
	case "", "off":
		return "off", nil
	case "shadow", "registry":
		return m, nil
	default:
		return "", fmt.Errorf("invalid FX_RATE_SOURCE_MODE %q: allowed values are off, shadow or registry", raw)
	}
}

// ParsePeriodGateMode validates PERIOD_GATE_MODE: "off" (also when unset),
// "shadow" or "enforce". Anything else fails startup: silently treating a typo
// as "off" would make operators believe a gate is running when it is not.
func ParsePeriodGateMode(raw string) (string, error) {
	switch m := strings.ToLower(strings.TrimSpace(raw)); m {
	case "", "off":
		return "off", nil
	case "shadow", "enforce":
		return m, nil
	default:
		return "", fmt.Errorf("invalid PERIOD_GATE_MODE %q: allowed values are off, shadow or enforce", raw)
	}
}
