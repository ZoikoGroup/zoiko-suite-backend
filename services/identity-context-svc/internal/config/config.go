// Package config provides typed, env-driven configuration for identity-context-svc.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds all runtime configuration for identity-context-svc.
// All values are sourced from environment variables — no hard-coded secrets.
type Config struct {
	Port int

	// MTLS* enable the mutual-TLS listener gateway-auth-svc's mTLS client
	// calls (SEC-INV-05; Group 1 register S5-B1). Off unless MTLS_ENABLED.
	MTLSEnabled            bool
	MTLSPort               int
	MTLSManagementURL      string
	MTLSBootstrapTokenPath string
	// MTLSAllowedClients lists the client certificate CNs admitted on the
	// mTLS listener; empty admits any certificate the platform CA issued.
	MTLSAllowedClients []string

	// JWT envelope signing (Q2 — signed short-lived JWT)
	// Production: RS256 via KMS-backed keypair through Secret Vault Integration Service.
	JWTSigningPrivateKeyPath string
	JWTKeyID                 string

	// JWTSigningSecret is DEPRECATED and ignored: the access token is signed
	// by the keyring like every other token (AU-05). Still read so a
	// deployment that sets it gets a warning rather than a silent no-op.
	JWTSigningSecret      string
	JWTIssuer             string
	JWTAudienceInternal   string
	EnvelopeJWTTTLSeconds int

	// IdPTokenTTLSeconds is the lifetime of the bearer token POST
	// /v1/authenticate mints. It is an intermediate credential exchanged
	// immediately for an identity envelope, so it is short by default: the
	// window in which a stolen one is useful should be measured against the
	// round trip that redeems it, not against a user's working day.
	IdPTokenTTLSeconds int

	// Password hashing (argon2id). See internal/credential.
	//
	// ArgonMemoryKiB multiplied by ArgonMaxConcurrent is the peak memory the
	// authentication path can hold at once, and this service runs under a
	// 256 MiB container limit. Raising either without checking the other is
	// how a password-guessing attempt becomes an OOM kill of a Tier 0 service.
	ArgonMemoryKiB     int
	ArgonIterations    int
	ArgonParallelism   int
	ArgonMaxConcurrent int

	// Lockout policy for online password guessing.
	AuthMaxFailedAttempts   int
	AuthLockDurationSeconds int
	// AuthLockUntilUnlocked (AUTH_LOCK_UNTIL_UNLOCKED, default true since
	// 11 Dec 2026): a locked password stays locked until an administrator
	// unlocks it, and the sign-in page says to contact them. false restores
	// the timed lock of AuthLockDurationSeconds.
	AuthLockUntilUnlocked bool

	DB    DBConfig
	Redis RedisConfig
	Kafka KafkaConfig

	// EventResidencyRegion is the residency region stamped on every event this
	// service emits (ZS-EVENT-001 section 14, EVENT_RESIDENCY_REGION). Required.
	EventResidencyRegion string

	// Upstream Tier 0 service base URLs (read-only calls only)
	TenantRegistryURL string
	AccessControlURL  string

	// TenantRegistryMTLSURL, when set, sends every tenant-registry call to this
	// URL (the registry's mTLS listener) with this service's own workload
	// certificate, provisioned from MTLS_MANAGEMENT_SERVICE_URL with
	// MTLS_BOOTSTRAP_TOKEN_PATH. The registry's identity gate in require mode
	// admits a caller with no envelope only as a registered mTLS peer, and a
	// context resolve has no envelope yet: it is what mints one. Empty means
	// plain HTTP to TenantRegistryURL.
	TenantRegistryMTLSURL string

	// AccessControlMTLSURL, when set, sends the access-control-svc calls (the
	// permission-bundle reads of a context resolve and federation
	// provisioning) to its mTLS listener with this service's own workload
	// certificate, from the same bootstrap token (tracker RG-4). Like the
	// registry, access-control-svc in require mode admits a caller with no
	// envelope only as a registered mTLS peer. Empty means plain HTTP to
	// AccessControlURL.
	AccessControlMTLSURL string

	// CommercialAccountURL is COM-03 Entitlement (commercial-account-svc), the
	// "commercial entitlement read model" §4 names for the entitlement context
	// reference. Empty leaves it UPSTREAM_NOT_CONFIGURED. ServicePrincipalID is
	// this service's identity there (platform COMMERCIAL_RESTRICTION_READ).
	CommercialAccountURL string
	ServicePrincipalID   string

	// CursorSigningKey signs the next_cursor of every console list (API-4) so
	// a cursor is bound to the tenant, route and filter that minted it.
	// CURSOR_SIGNING_KEY_HEX, at least 32 bytes; required in staging and
	// production. Local and development generate one per process, which only
	// means a cursor does not survive a restart.
	CursorSigningKey []byte

	// IDPClientChannels maps a verified IdP client id (azp) to its §4 source
	// channel: IDP_CLIENT_CHANNELS="zoiko-console=web,zoiko-mobile=mobile".
	IDPClientChannels map[string]string

	// IDPClientSecretsFile is a JSON object mapping each confidential login
	// client to the SHA-256 of its secret: {"zoiko-console":"sha256:<hex>"}.
	// /v1/authenticate stamps azp only for a client that proves its secret
	// (Group 1 register R-1). Empty registers no clients.
	IDPClientSecretsFile string
	// IDPClientAuth is "optional" (default: a login without a client still
	// succeeds, with an asserted channel) or "required" (it is refused).
	IDPClientAuth string

	// ── TOTP second factor (migration 000012) ────────────────────────────────

	// MFASecretKeys is the keyring TOTP secrets are encrypted under at rest,
	// by key id; MFASecretKeyID is the current one. From MFA_SECRET_KEY
	// (base64, 32 bytes), MFA_SECRET_KEY_ID (default "k1") and, during a
	// rotation, MFA_SECRET_PREVIOUS_KEYS="<id>:<base64>;<id>:<base64>". Empty
	// disables the MFA routes (503); required in staging and production.
	MFASecretKeys  map[string][]byte
	MFASecretKeyID string
	// MFAMaxFailedAttempts / MFALockDurationSeconds: a factor's own lockout.
	MFAMaxFailedAttempts   int
	MFALockDurationSeconds int
	// MFARecentAuthSeconds is how recent an authentication must be to enrol a
	// first factor, or (as an MFA authentication) to replace or revoke one.
	MFARecentAuthSeconds int
	// MFATOTPSkewSteps is the RFC 6238 drift allowance either side (0-2).
	MFATOTPSkewSteps int
	// MFAIssuerLabel is the issuer an authenticator app shows.
	MFAIssuerLabel string

	// AuthPlane is the 15 Oct 2026 auth closure's settings (keys, OIDC,
	// throttling, lifecycle, federation, WebAuthn). See config_authplane.go.
	AuthPlane AuthPlaneConfig

	// Authorization Service URL for admin mutation authorization checks.
	// Must be set in production/staging; a placeholder is allowed only in local development.
	AuthzServiceURL string

	// AuthzEnv is the tier authz.NewClient applies its production guard
	// against. It DEFAULTS TO Environment and may never downgrade it — see
	// the derivation in Load, which is the whole reason this field is not
	// simply read from its own variable.
	AuthzEnv string

	// OTELExporterEndpoint is where internal/telemetry sends OTLP/HTTP
	// traces (03-microservices.md §3.8's Observability Baseline).
	OTELExporterEndpoint string

	// SIEMServiceURL is siem-integration-svc. Empty disables streaming —
	// see internal/siem's doc comment.
	SIEMServiceURL string

	// ── GOV-01 completion ────────────────────────────────────────────────────

	// Environment is the deployment tier stamped on every
	// TenantContextDecision. One of local/development/staging/production; the
	// schema CHECKs the same four, so an invalid value here would surface as a
	// constraint violation on the first resolution rather than at boot.
	Environment string

	// DeploymentRegion is where this instance runs, compared against each
	// entity's data residency policy.
	DeploymentRegion string

	// AllowedResidencyPolicies is the set of data_residency_policy_id values
	// this region may serve. EMPTY DISABLES ENFORCEMENT, which is the correct
	// default for a control being introduced into a running estate: refusing
	// every resolution until somebody populates a list would take the platform
	// down, and a control that does that on deployment gets reverted rather
	// than fixed.
	AllowedResidencyPolicies []string

	// IngressPolicy is "observe" (default) or "strict". Observe records the
	// ingress and refuses a MISMATCH but permits an unbound identifier; strict
	// refuses an unbound one too. See context.IngressPolicy.
	IngressPolicy string

	// SoDServiceURL is GOV-04. Mandatory in staging/production, where
	// sod.NewChecker refuses to build a stub.
	SoDServiceURL string

	// SupportContextMaxTTLSeconds bounds a break-glass elevation. The spec's
	// invariant is "time-limited"; without a ceiling that means "expires
	// eventually", which a caller can set to a decade.
	SupportContextMaxTTLSeconds     int
	SupportContextDefaultTTLSeconds int

	// SessionEvidenceRetentionDays is how long session evidence is kept before
	// disposition. Zero leaves disposition_due_at NULL, which the sweep reads
	// as "never due" — the safe default, because a misconfigured period should
	// keep evidence too long rather than delete it early.
	SessionEvidenceRetentionDays int

	// MaxSessionsPerPrincipal caps how many live sessions one principal may
	// hold at once (ZS-IAM-001 §15 session-concurrency control). Zero means
	// uncapped. When a new session would exceed it, the principal's oldest
	// live session is invalidated first.
	MaxSessionsPerPrincipal int

	// SessionCapWorkload caps concurrent sessions of a service account or API
	// client (SESSION_CAP_WORKLOAD, default 20; 0 = uncapped). Workloads never
	// draw on MaxSessionsPerPrincipal.
	SessionCapWorkload int

	// RetentionSweepIntervalMinutes is how often the disposition sweep runs.
	RetentionSweepIntervalMinutes int

	// OutboxRetentionDays is how long DELIVERED outbox rows are kept before
	// being purged. They carry no evidential weight of their own.
	OutboxRetentionDays int

	// OutboxRelayBatchSize and OutboxRelayPollMillis tune the outbox drain.
	OutboxRelayBatchSize  int
	OutboxRelayPollMillis int

	// SupportReviewIntervalMinutes is how often expired-but-unreviewed support
	// contexts are reported. Zero disables the reconciler, which should only
	// ever be done deliberately: an unreviewed break-glass is the control's
	// most common silent failure.
	SupportReviewIntervalMinutes int

	// IngressBindingTTLSeconds is the FRESH/STALE boundary of §4's cache state
	// model for ingress bindings. IngressChecker.WithBindingTTL has existed
	// since the model was named and nothing called it, so no binding could ever
	// be STALE. A stale binding is still admitted — §4 permits bounded-TTL
	// reads for non-material queries — so this default labels, it does not
	// refuse. Zero disables staleness.
	IngressBindingTTLSeconds int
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
	// Empty means the server default, which is what a database-per-service
	// deployment uses: the service owns a whole database and its tables sit in
	// that database's public schema.
	//
	// A managed single-database host cannot express the 63 databases
	// deployments/init-db.sh creates, so each service gets a schema instead. The
	// migrations need no change -- they say CREATE TABLE, which lands wherever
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
// The password used to be interpolated bare, which silently produces a
// MALFORMED DSN for any password containing a space, a single quote or a
// backslash -- and managed database providers generate exactly those. The
// resulting connection error names whichever parameter the stray character
// happened to split, so it reads as a typo in an unrelated field rather than
// as a quoting problem.
//
// libpq's rule for a quoted value is that a backslash and a single quote are
// each escaped with a backslash. Written as an explicit loop rather than a
// strings.NewReplacer because the replacer's arguments would be raw string
// literals whose contents are themselves backslashes, where correct-by-one-level
// and wrong-by-two look identical at a glance.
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

type RedisConfig struct {
	// URL is a complete connection string and, when non-empty, is the ONLY
	// field read — Host, Port, Password and TLSEnabled are ignored. Managed
	// Redis (Upstash, Redis Cloud, ElastiCache Serverless) hands out exactly
	// one string:
	//
	//   rediss://default:<token>@<name>-<id>.upstash.io:6379
	//
	// The scheme is `rediss`, with two s. Plain `redis://` leaves TLS off and a
	// managed endpoint drops the connection rather than speaking cleartext,
	// which arrives as an i/o timeout on the startup Ping — not as the
	// authentication error the missing TLS actually is.
	URL string

	Host string
	Port int
	// Password is empty for the local container, which runs without
	// requirepass. Every managed endpoint requires it.
	Password string
	// TLSEnabled wraps a Host/Port connection in TLS. Ignored when URL is set,
	// where the scheme decides instead.
	TLSEnabled bool

	// SessionTTLSeconds — hot-path cache TTL for signed envelope JWT (default 5 min)
	SessionTTLSeconds int
	// RoleProfileTTLSeconds — role profile cache TTL (default 15 min)
	RoleProfileTTLSeconds int
}

type KafkaConfig struct {
	Brokers []string
	GroupID string
	// Topic is where this service PUBLISHES (via the outbox relay).
	Topic string
	// ConsumeTopics is where it READS. Separate from Topic because the events
	// it acts on are published by other services on their own topics: until
	// 2026-09-28 the reader was pointed at Topic alone, so authority.revoked,
	// role.updated and entity.updated never arrived and no revocation ended a
	// session. See DefaultConsumeTopics.
	ConsumeTopics []string
}

// DefaultConsumeTopics are the topics carrying the events internal/events
// handles, named by the producer that owns each one. A topic is added here when
// a producer of a handled event is found — grep the producer's config, never
// the spec, for the wire name.
var DefaultConsumeTopics = []string{
	"zoiko.identity.events",            // principal lifecycle; own events are dropped by the self-source guard
	"zoiko.delegated-authority.events", // authority.revoked / authority.expired / authority.delegated
	"zoiko.access-control.events",      // role.updated
	"zoiko.entity.events",              // entity.updated (tenant-entity-registry-svc)
	"zoiko.authorization.events",       // iam.assignment.* (authorization-svc, IAM-09)
}

// Load reads configuration from environment variables with safe defaults.
// Returns an error if any mandatory value is missing or invalid.
func Load() (*Config, error) {
	cfg := &Config{
		Port:                     envInt("PORT", 8080),
		JWTSigningSecret:         env("JWT_SIGNING_SECRET", ""),
		JWTIssuer:                env("JWT_ISSUER", "identity-context-svc"),
		JWTAudienceInternal:      env("JWT_AUDIENCE", "zoiko-internal"),
		JWTSigningPrivateKeyPath: env("JWT_SIGNING_PRIVATE_KEY_PATH", "./envelope_signing_key.pem"),
		JWTKeyID:                 env("JWT_KEY_ID", "envelope-signing-key-1"),

		EnvelopeJWTTTLSeconds: envInt("ENVELOPE_JWT_TTL_SECONDS", 300),
		IdPTokenTTLSeconds:    envInt("IDP_TOKEN_TTL_SECONDS", 300),

		ArgonMemoryKiB:     envInt("ARGON2_MEMORY_KIB", 19456),
		ArgonIterations:    envInt("ARGON2_ITERATIONS", 2),
		ArgonParallelism:   envInt("ARGON2_PARALLELISM", 1),
		ArgonMaxConcurrent: envInt("ARGON2_MAX_CONCURRENT", 4),

		AuthMaxFailedAttempts:   envInt("AUTH_MAX_FAILED_ATTEMPTS", 5),
		AuthLockDurationSeconds: envInt("AUTH_LOCK_DURATION_SECONDS", 900),
		AuthLockUntilUnlocked:   envBool("AUTH_LOCK_UNTIL_UNLOCKED", true),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "identity_context"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
			// Empty keeps the server default schema, which is what the
			// database-per-service local stack uses. Set to this service's
			// schema name when the database is a managed single-database host.
			Schema: env("DB_SCHEMA", ""),
			// pgx tuning that varies by deployment, not by service. Required
			// when connecting through a transaction-mode connection pooler:
			// "default_query_exec_mode=exec statement_cache_capacity=0".
			Options: env("DB_OPTIONS", ""),
		},
		Redis: RedisConfig{
			URL:                   env("REDIS_URL", ""),
			Host:                  env("REDIS_HOST", "localhost"),
			Port:                  envInt("REDIS_PORT", 6379),
			Password:              env("REDIS_PASSWORD", ""),
			TLSEnabled:            envBool("REDIS_TLS_ENABLED", false),
			SessionTTLSeconds:     envInt("SESSION_CACHE_TTL_SECONDS", 300),
			RoleProfileTTLSeconds: envInt("ROLE_PROFILE_CACHE_TTL_SECONDS", 900),
		},
		EventResidencyRegion: env("EVENT_RESIDENCY_REGION", ""),
		Kafka: KafkaConfig{
			Brokers: strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID: env("KAFKA_GROUP_ID", "identity-context-svc"),
			Topic:   env("KAFKA_EVENTS_TOPIC", "zoiko.identity.events"),
			// envList returns nil for unset or blank, so the default applies.
			// There is deliberately no "off" value: a consumer reading nothing
			// is the defect being fixed.
			ConsumeTopics: envList("KAFKA_CONSUME_TOPICS"),
		},
		TenantRegistryURL:    env("TENANT_REGISTRY_URL", "http://tenant-registry-svc"),
		AccessControlURL:     env("ACCESS_CONTROL_URL", "http://access-control-svc"),
		CommercialAccountURL: env("COMMERCIAL_ACCOUNT_URL", ""),
		ServicePrincipalID:   env("IDENTITY_SERVICE_PRINCIPAL_ID", "svc-identity-context"),
		IDPClientChannels:    envPairs("IDP_CLIENT_CHANNELS"),
		IDPClientSecretsFile: env("IDP_CLIENT_SECRETS_FILE", ""),
		IDPClientAuth:        strings.ToLower(env("IDP_CLIENT_AUTH", "optional")),

		MFASecretKeyID:         env("MFA_SECRET_KEY_ID", "k1"),
		MFAMaxFailedAttempts:   envInt("MFA_MAX_FAILED_ATTEMPTS", 5),
		MFALockDurationSeconds: envInt("MFA_LOCK_DURATION_SECONDS", 900),
		MFARecentAuthSeconds:   envInt("MFA_RECENT_AUTH_SECONDS", 900),
		MFATOTPSkewSteps:       envInt("MFA_TOTP_SKEW_STEPS", 1),
		MFAIssuerLabel:         env("MFA_ISSUER_LABEL", "ZoikoSuite"),
		AuthzServiceURL:        env("AUTHZ_SERVICE_URL", "http://authorization-svc"),
		AuthzEnv:               env("AUTHZ_ENV", ""), // derived below; never defaulted here
		OTELExporterEndpoint:   env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),
		SIEMServiceURL:         env("SIEM_SERVICE_URL", ""),

		Environment:              env("DEPLOY_ENVIRONMENT", "local"),
		DeploymentRegion:         env("DEPLOYMENT_REGION", "local"),
		AllowedResidencyPolicies: envList("ALLOWED_RESIDENCY_POLICIES"),
		IngressPolicy:            env("INGRESS_POLICY", "observe"),
		SoDServiceURL:            env("SOD_SERVICE_URL", ""),

		SupportContextMaxTTLSeconds:     envInt("SUPPORT_CONTEXT_MAX_TTL_SECONDS", 4*60*60),
		SupportContextDefaultTTLSeconds: envInt("SUPPORT_CONTEXT_DEFAULT_TTL_SECONDS", 60*60),

		SessionEvidenceRetentionDays:  envInt("SESSION_EVIDENCE_RETENTION_DAYS", 0),
		MaxSessionsPerPrincipal:       envInt("MAX_SESSIONS_PER_PRINCIPAL", 5),
		SessionCapWorkload:            envInt("SESSION_CAP_WORKLOAD", 20),
		RetentionSweepIntervalMinutes: envInt("RETENTION_SWEEP_INTERVAL_MINUTES", 360),
		OutboxRetentionDays:           envInt("OUTBOX_RETENTION_DAYS", 7),
		OutboxRelayBatchSize:          envInt("OUTBOX_RELAY_BATCH_SIZE", 100),
		OutboxRelayPollMillis:         envInt("OUTBOX_RELAY_POLL_MILLIS", 1000),
		SupportReviewIntervalMinutes:  envInt("SUPPORT_REVIEW_INTERVAL_MINUTES", 60),
		IngressBindingTTLSeconds:      envInt("INGRESS_BINDING_TTL_SECONDS", 24*60*60),
	}

	// Lockout must actually bound guessing. A zero or negative threshold would
	// read as "lock immediately" or "never lock" depending on the comparison,
	// and neither is a setting anyone means to choose.
	if cfg.AuthMaxFailedAttempts < 1 {
		return nil, errors.New("AUTH_MAX_FAILED_ATTEMPTS must be at least 1")
	}
	if cfg.AuthLockDurationSeconds < 1 {
		return nil, errors.New("AUTH_LOCK_DURATION_SECONDS must be at least 1")
	}
	// The argon2id cost factors are validated by credential.Params.Validate at
	// hasher construction; only the concurrency cap is this package's to check,
	// since it is the term that has no meaning inside the algorithm.
	if cfg.ArgonMaxConcurrent < 1 {
		return nil, errors.New("ARGON2_MAX_CONCURRENT must be at least 1")
	}

	// The environment is written into a column with a CHECK constraint on the
	// same four values. Validating here turns what would be a constraint
	// violation on the first resolution — after the service is live and
	// serving — into a refusal to start.
	switch cfg.Environment {
	case "local", "development", "staging", "production":
	default:
		return nil, fmt.Errorf(
			"DEPLOY_ENVIRONMENT %q is invalid: expected local, development, staging or production",
			cfg.Environment)
	}

	// AUTHZ_ENV DEFAULTS TO THE DEPLOYMENT ENVIRONMENT AND MAY NOT DOWNGRADE IT.
	//
	// It used to default to "development" independently of
	// DEPLOY_ENVIRONMENT, and nothing in the estate ever set it — not the
	// compose file, not the Kubernetes manifests, not the runbook. The effect
	// was that authz.NewClient's production guard could not fire in ANY
	// deployment: a production service that never set AUTHZ_SERVICE_URL took
	// the default placeholder, was told it was in development, and built the
	// PERMIT-ALL STUB, announcing it in a warning log nobody reads.
	//
	// A second environment variable naming the same fact is a second chance to
	// get it wrong, and one nobody was taking. The tier is now derived from the
	// tier, and an explicit AUTHZ_ENV may only agree with it.
	if cfg.AuthzEnv == "" {
		cfg.AuthzEnv = cfg.Environment
	}
	if cfg.Environment == "production" || cfg.Environment == "staging" {
		if !strings.EqualFold(cfg.AuthzEnv, cfg.Environment) {
			return nil, fmt.Errorf(
				"AUTHZ_ENV %q cannot downgrade DEPLOY_ENVIRONMENT %q: it would disable the authorization guard that refuses a placeholder authorization-svc",
				cfg.AuthzEnv, cfg.Environment)
		}
	}

	switch cfg.IngressPolicy {
	case "observe", "strict":
	default:
		return nil, fmt.Errorf("INGRESS_POLICY %q is invalid: expected observe or strict", cfg.IngressPolicy)
	}

	// A support window with no ceiling is a standing back door, so this is a
	// hard floor rather than a default that can be configured away.
	if cfg.SupportContextMaxTTLSeconds < 60 {
		return nil, errors.New("SUPPORT_CONTEXT_MAX_TTL_SECONDS must be at least 60")
	}
	if cfg.SupportContextDefaultTTLSeconds > cfg.SupportContextMaxTTLSeconds {
		return nil, errors.New("SUPPORT_CONTEXT_DEFAULT_TTL_SECONDS cannot exceed SUPPORT_CONTEXT_MAX_TTL_SECONDS")
	}

	// Staging and production must have a real GOV-04. sod.NewChecker refuses
	// to build a stub there, but it does so at wiring time and this message is
	// the one an operator can act on.
	if cfg.Environment == "production" || cfg.Environment == "staging" {
		if cfg.SoDServiceURL == "" {
			return nil, fmt.Errorf(
				"SOD_SERVICE_URL is required in %s: without it segregation of duties is not enforced on privileged commands",
				cfg.Environment)
		}
	}

	if len(cfg.Kafka.ConsumeTopics) == 0 {
		cfg.Kafka.ConsumeTopics = append([]string(nil), DefaultConsumeTopics...)
	}

	// ── Login clients and the second factor ──────────────────────────────────
	switch cfg.IDPClientAuth {
	case "optional", "required":
	default:
		return nil, fmt.Errorf("IDP_CLIENT_AUTH %q is invalid: expected optional or required", cfg.IDPClientAuth)
	}
	if cfg.IDPClientAuth == "required" && cfg.IDPClientSecretsFile == "" {
		return nil, errors.New("IDP_CLIENT_AUTH=required needs IDP_CLIENT_SECRETS_FILE: no client could ever log in")
	}
	// IC-FE-4 / S1-B1: outside local the console must authenticate as a confidential
	// client; the fallback local credential list is a development-only crutch.
	if cfg.Environment != "local" && cfg.IDPClientAuth != "required" {
		return nil, fmt.Errorf("IDP_CLIENT_AUTH must be 'required' in %s: the console must present a verified client credential (IDP_CLIENT_SECRETS_FILE)", cfg.Environment)
	}

	keys, err := mfaKeyring(env("MFA_SECRET_KEY", ""), cfg.MFASecretKeyID, env("MFA_SECRET_PREVIOUS_KEYS", ""))
	if err != nil {
		return nil, err
	}
	cfg.MFASecretKeys = keys
	if len(keys) == 0 && (cfg.Environment == "production" || cfg.Environment == "staging") {
		// Without the key no factor can be enrolled or used, so no envelope can
		// ever carry mfa_verified, and authorization-svc refuses every JIT and
		// break-glass session (ZS-IAM-001 §13/§14). Refused at boot rather than
		// discovered during an incident.
		return nil, fmt.Errorf("MFA_SECRET_KEY is required in %s: without it no second factor exists and no privileged session can be issued", cfg.Environment)
	}
	if cfg.Environment == "production" || cfg.Environment == "staging" {
		for id, k := range keys {
			if string(k) == localMFAKey {
				return nil, fmt.Errorf("MFA key %q is the local key published in deployments/docker-compose.yml: %s needs its own from the secret store", id, cfg.Environment)
			}
		}
	}
	if cfg.MFAMaxFailedAttempts < 1 {
		return nil, errors.New("MFA_MAX_FAILED_ATTEMPTS must be at least 1")
	}
	if cfg.MFALockDurationSeconds < 1 {
		return nil, errors.New("MFA_LOCK_DURATION_SECONDS must be at least 1")
	}
	if cfg.MFARecentAuthSeconds < 60 {
		return nil, errors.New("MFA_RECENT_AUTH_SECONDS must be at least 60")
	}
	if cfg.MFATOTPSkewSteps < 0 || cfg.MFATOTPSkewSteps > 2 {
		// RFC 6238 §5.2 recommends at most one step; two is the most any
		// deployment should need, and more widens the replay and guessing window.
		return nil, errors.New("MFA_TOTP_SKEW_STEPS must be between 0 and 2")
	}

	cfg.MTLSEnabled = envBool("MTLS_ENABLED", false)
	cfg.MTLSPort = envInt("MTLS_PORT", 8449)
	cfg.MTLSManagementURL = env("MTLS_MANAGEMENT_SERVICE_URL", "")
	cfg.MTLSBootstrapTokenPath = env("MTLS_BOOTSTRAP_TOKEN_PATH", "")
	for _, s := range strings.Split(env("MTLS_ALLOWED_CLIENTS", ""), ",") {
		if s = strings.TrimSpace(s); s != "" {
			cfg.MTLSAllowedClients = append(cfg.MTLSAllowedClients, s)
		}
	}
	if cfg.MTLSEnabled && cfg.MTLSManagementURL == "" {
		return nil, fmt.Errorf("MTLS_ENABLED=true needs MTLS_MANAGEMENT_SERVICE_URL: the listener's certificate comes from mtls-management-svc")
	}
	cfg.TenantRegistryMTLSURL = strings.TrimSpace(env("TENANT_REGISTRY_MTLS_URL", ""))
	if cfg.TenantRegistryMTLSURL != "" && (cfg.MTLSManagementURL == "" || cfg.MTLSBootstrapTokenPath == "") {
		return nil, fmt.Errorf("TENANT_REGISTRY_MTLS_URL needs MTLS_MANAGEMENT_SERVICE_URL and MTLS_BOOTSTRAP_TOKEN_PATH: the client certificate comes from mtls-management-svc")
	}
	cfg.AccessControlMTLSURL = strings.TrimSpace(env("ACCESS_CONTROL_MTLS_URL", ""))
	if cfg.AccessControlMTLSURL != "" && (cfg.MTLSManagementURL == "" || cfg.MTLSBootstrapTokenPath == "") {
		return nil, fmt.Errorf("ACCESS_CONTROL_MTLS_URL needs MTLS_MANAGEMENT_SERVICE_URL and MTLS_BOOTSTRAP_TOKEN_PATH: the client certificate comes from mtls-management-svc")
	}

	if err := loadAuthPlane(cfg); err != nil {
		return nil, err
	}
	// IAM-2: outside local development a resolve must be able to read the
	// tenant's commercial entitlement; without the URL every session would
	// carry UPSTREAM_NOT_CONFIGURED and nobody would notice.
	if cfg.Environment != "local" && strings.TrimSpace(cfg.CommercialAccountURL) == "" {
		return nil, fmt.Errorf("COMMERCIAL_ACCOUNT_URL is required in %s: the entitlement context reference (IAM-2) is read from commercial-account-svc", cfg.Environment)
	}

	key, err := cursorSigningKey(os.Getenv("CURSOR_SIGNING_KEY_HEX"), cfg.Environment)
	if err != nil {
		return nil, err
	}
	cfg.CursorSigningKey = key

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

// envList reads a comma-separated variable into a slice, dropping empties.
//
// An unset variable and one set to "" both yield nil rather than []string{""},
// which matters: the residency check treats an empty list as "enforcement off"
// and a list containing one empty string would enforce against a policy id
// nothing can ever match, refusing every resolution.
func envList(key string) []string {
	raw := os.Getenv(key)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func envBool(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

// localMFAKey is the key deployments/docker-compose.yml publishes for local
// stacks (MFA_SECRET_KEY is its base64). It is in git, so it protects nothing:
// staging and production refuse it anywhere in the keyring.
const localMFAKey = "local-dev-mfa-key-32-bytes-long!"

// envPairs parses "a=b,c=d" into a map; blanks and malformed pairs are skipped.
// mfaKeyring decodes the TOTP secret keyring. current is MFA_SECRET_KEY under
// currentID; previous is "<id>:<base64>;<id>:<base64>", kept for decryption
// during a rotation. Every key must decode to exactly 32 bytes. An empty
// current key with no previous keys yields an empty ring (MFA disabled); a
// previous key without a current one is refused, because nothing could be
// enrolled.
func mfaKeyring(current, currentID, previous string) (map[string][]byte, error) {
	keys := map[string][]byte{}
	decode := func(id, b64 string) error {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if err != nil {
			return fmt.Errorf("MFA key %q is not valid base64: %w", id, err)
		}
		if len(raw) != 32 {
			return fmt.Errorf("MFA key %q decodes to %d bytes, want 32 (AES-256)", id, len(raw))
		}
		keys[id] = raw
		return nil
	}
	for _, part := range strings.Split(previous, ";") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		id, b64, ok := strings.Cut(part, ":")
		if !ok || strings.TrimSpace(id) == "" {
			return nil, errors.New(`MFA_SECRET_PREVIOUS_KEYS must be "<id>:<base64>;<id>:<base64>"`)
		}
		if err := decode(strings.TrimSpace(id), b64); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(current) == "" {
		if len(keys) > 0 {
			return nil, errors.New("MFA_SECRET_PREVIOUS_KEYS is set but MFA_SECRET_KEY is not: new factors could not be enrolled")
		}
		return nil, nil
	}
	if strings.TrimSpace(currentID) == "" {
		return nil, errors.New("MFA_SECRET_KEY_ID must not be empty")
	}
	if err := decode(currentID, current); err != nil {
		return nil, err
	}
	return keys, nil
}

func envPairs(key string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(os.Getenv(key), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			out[strings.TrimSpace(k)] = strings.ToLower(strings.TrimSpace(v))
		}
	}
	return out
}

// cursorSigningKey decodes CURSOR_SIGNING_KEY_HEX. Staging and production must
// set it, so every replica verifies the cursors the others mint.
func cursorSigningKey(raw, environment string) ([]byte, error) {
	if raw == "" {
		if environment == "staging" || environment == "production" {
			return nil, fmt.Errorf("CURSOR_SIGNING_KEY_HEX is required in %s: replicas must share the key that signs list cursors", environment)
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate cursor signing key: %w", err)
		}
		return key, nil
	}
	key, err := hex.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("CURSOR_SIGNING_KEY_HEX must be hex-encoded: %w", err)
	}
	if len(key) < 32 {
		return nil, fmt.Errorf("CURSOR_SIGNING_KEY_HEX must be at least 32 bytes, got %d", len(key))
	}
	return key, nil
}
