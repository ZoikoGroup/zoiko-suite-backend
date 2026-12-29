// Package domain defines all canonical types for identity-context-svc.
// Field names are verbatim from docs/architecture/04-data-model.md §06.1.
package domain

import (
	"encoding/json"
	"errors"
	"time"
)

// ---------------------------------------------------------------------------
// Principal  (data-model §06.1)
// ---------------------------------------------------------------------------

// Principal is owned by this service. PII fields (Email, DisplayName) are
// subject to the data_residency_policy_id of the owning tenant.
type Principal struct {
	PrincipalID             string          `json:"principal_id"`
	TenantID                string          `json:"tenant_id"`
	PrincipalType           PrincipalType   `json:"principal_type"`
	IdentityProviderSubject string          `json:"identity_provider_subject"`
	Email                   string          `json:"email"`        // PII
	DisplayName             string          `json:"display_name"` // PII
	Status                  PrincipalStatus `json:"status"`
	CreatedAt               time.Time       `json:"created_at"`
	DataClassification      string          `json:"data_classification"`
	// RecordVersion is the optimistic-concurrency token (migration 000016).
	RecordVersion int64 `json:"record_version"`
}

// ---------------------------------------------------------------------------
// PrincipalRoleAssignment  (data-model §06.1)
// ---------------------------------------------------------------------------

type PrincipalRoleAssignment struct {
	AssignmentID  string    `json:"assignment_id"`
	PrincipalID   string    `json:"principal_id"`
	RoleID        string    `json:"role_id"`
	LegalEntityID *string   `json:"legal_entity_id"` // nullable — entity-scoped
	EffectiveFrom time.Time `json:"effective_from"`
	EffectiveTo   time.Time `json:"effective_to"`
	AssignedBy    string    `json:"assigned_by"`
}

// ---------------------------------------------------------------------------
// DelegatedAuthority  (data-model §06.1)
// ---------------------------------------------------------------------------

type DelegatedAuthority struct {
	DelegatedAuthorityID string             `json:"delegated_authority_id"`
	DelegatorPrincipalID string             `json:"delegator_principal_id"`
	DelegatePrincipalID  string             `json:"delegate_principal_id"`
	ScopeType            ScopeType          `json:"scope_type"`
	LegalEntityID        *string            `json:"legal_entity_id"` // nullable
	AuthorityLimitType   AuthorityLimitType `json:"authority_limit_type"`
	AuthorityLimitValue  float64            `json:"authority_limit_value"`
	EffectiveFrom        time.Time          `json:"effective_from"`
	EffectiveTo          time.Time          `json:"effective_to"`
	RevocationStatus     RevocationStatus   `json:"revocation_status"`
}

// ---------------------------------------------------------------------------
// SessionContext  (data-model §06.1 — added per Q1 resolution)
//
// Ephemeral by lifecycle, evidential by obligation.
// Written once per resolved session; NEVER mutated.
// PII-classified: device fingerprints, IP signals, geolocation derivatives.
// Mandatory data_residency_policy_id per doctrine and data-model §06.3.
// ---------------------------------------------------------------------------

type SessionContext struct {
	SessionContextID string       `json:"session_context_id"`
	PrincipalID      string       `json:"principal_id"`
	TenantID         string       `json:"tenant_id"`
	LegalEntityID    string       `json:"legal_entity_id"`
	CorrelationID    string       `json:"correlation_id"`
	TrustPosture     TrustPosture `json:"trust_posture"`
	// MFAVerified is a point-in-time attestation only.
	// AuthZ Service evaluates sufficiency; no callback into this service required (Q4).
	MFAVerified bool `json:"mfa_verified"`
	// DeviceTrustScore is nil when no device signal was available, which is
	// every session today — no device fingerprint reaches this service.
	//
	// A pointer rather than an int because 0 is the WORST possible score, not
	// the absence of one. Persisting a literal 0 said "this device was assessed
	// and found maximally untrustworthy" about every session ever issued.
	//
	// Risk uses a source sentinel (UNAVAILABLE) instead of nil because a risk
	// score has several possible producers worth naming. Device trust has one,
	// so present-or-absent carries the whole distinction.
	DeviceTrustScore *int `json:"device_trust_score"`
	// AdaptiveRiskScore is sourced from RiskSignalCache ONLY.
	// resolve() NEVER calls the Intelligence Plane or any Tier 2/3 service (Q3).
	AdaptiveRiskScore int    `json:"adaptive_risk_score"`
	RiskSignalSource  string `json:"risk_signal_source"`
	// EnvelopeJWTJTI is the JWT ID of the issued IdentityContextEnvelope.
	EnvelopeJWTJTI string `json:"envelope_jwt_jti"`
	// AuthSessionID is the login session (OIDC sid) this session was
	// resolved under; ending it ends this session (AU-01). Empty for a
	// session resolved from a token minted before login sessions existed.
	AuthSessionID string `json:"auth_session_id,omitempty"`
	// ConcurrencyExempt keeps the human session-concurrency cap (ZS-IAM-001
	// §15, MAX_SESSIONS_PER_PRINCIPAL) off this session. Set by the resolver
	// for service accounts and API clients, which draw on their own, larger
	// SESSION_CAP_WORKLOAD instead: a workload may legitimately hold many
	// concurrent sessions, but not an unbounded number. Not persisted.
	ConcurrencyExempt bool      `json:"-"`
	IssuedAt          time.Time `json:"issued_at"`
	ExpiresAt         time.Time `json:"expires_at"`
	// InvalidatedAt is append-only. This record is NEVER deleted.
	InvalidatedAt      *time.Time          `json:"invalidated_at"`
	InvalidationReason *InvalidationReason `json:"invalidation_reason"`
	// DataResidencyPolicyID is MANDATORY — PII fields are residency-constrained.
	DataResidencyPolicyID string `json:"data_residency_policy_id"`
	SourceService         string `json:"source_service"`
	SchemaVersion         string `json:"schema_version"`

	// ── TenantContextDecision fields (spec section 18) ───────────────────────
	//
	// The spec defines this entity as "decision_id, subject, ingress source,
	// tenant, entity, environment, assurance, expires_at". Ingress source and
	// environment had no home before, so a decision could not be explained
	// after the fact and an ingress-bound tenant check had nothing to record.

	// IngressSource is the canonical ingress identifier the request arrived
	// on, or IngressUnknown when none was presented.
	IngressSource string `json:"ingress_source"`

	// Environment is the deployment tier the decision was made in. Recorded so
	// a session cannot be replayed across tiers without that being visible in
	// the evidence.
	Environment Environment `json:"environment"`

	// EvidenceID is the evidence object this decision produced, returned to
	// the caller so it can cite the decision that granted it.
	EvidenceID string `json:"evidence_id"`

	// SupportContextID is set only when the session was issued under a support
	// elevation, making every action taken during support attributable to the
	// grant that allowed it.
	//
	// Non-nil here now means VERIFIED: the resolver refuses a resolution whose
	// asserted grant is absent, expired, revoked, another principal's or
	// another tenant's. Before that check existed this field recorded whatever
	// string the client put in a header.
	SupportContextID *string `json:"support_context_id,omitempty"`

	// ── Canonical envelope facts (§4 server-resolved context / source inputs) ─

	// SourceChannel is the channel the request arrived on.
	SourceChannel string `json:"source_channel,omitempty"`

	// SourceChannelBasis records how SourceChannel was established.
	SourceChannelBasis SourceInputBasis `json:"source_channel_basis,omitempty"`

	// WorkloadID is the calling workload identity: the verified principal for
	// a service account or API client, empty for a human (see WorkloadIDBasis).
	WorkloadID string `json:"workload_id,omitempty"`

	// WorkloadIDBasis records how WorkloadID was established.
	WorkloadIDBasis SourceInputBasis `json:"workload_id_basis,omitempty"`

	// CausationID completes §4's "correlation/causation IDs". Correlation says
	// these records belong to one story; causation says this one happened
	// because of that one.
	CausationID string `json:"causation_id,omitempty"`

	// IngressBindingVersion is §4's "policy/version references" on the
	// decision evidence.
	//
	// The residency policy id and schema version were already recorded, but
	// neither says which revision of the ROUTING truth the resolution was
	// decided against. This does, so a decision is reproducible and not merely
	// replayable.
	IngressBindingVersion string `json:"ingress_binding_version,omitempty"`

	// EntitlementContextRef is §4's server-resolved "entitlement context
	// reference".
	//
	// Nil in every deployment today, and deliberately so. §4 names a
	// "commercial entitlement read model" as the dependency that resolves it;
	// its owner, COM-03 Entitlement, is not implemented anywhere in the
	// estate. Resolved through Resolver.WithEntitlementResolver the moment one
	// is wired. EntitlementContextStatus keeps "never resolved" visibly
	// distinct from "resolved to nothing".
	EntitlementContextRef *string `json:"entitlement_context_ref,omitempty"`

	// EntitlementContextStatus says whether EntitlementContextRef was resolved,
	// not configured, or unavailable.
	EntitlementContextStatus EntitlementContextStatus `json:"entitlement_context_status,omitempty"`

	// IngressCacheState is §4's FRESH / STALE / INVALIDATED as it applied to
	// the ingress binding this decision was checked against.
	IngressCacheState CacheFreshness `json:"ingress_cache_state,omitempty"`

	// ── Retention (GOV-09) ───────────────────────────────────────────────────

	RetentionClass string `json:"retention_class"`
	// DispositionDueAt is computed at write time so the sweep is an index scan
	// rather than a policy evaluation per row.
	DispositionDueAt *time.Time `json:"disposition_due_at,omitempty"`
	DisposedAt       *time.Time `json:"disposed_at,omitempty"`
	// RecordVersion is the optimistic-concurrency token (migration 000016).
	RecordVersion int64 `json:"record_version"`
}

// ---------------------------------------------------------------------------
// RiskSignalCache  (data-model §06.1)
//
// Asynchronously populated. Read by resolve() from Redis only.
// Written by a separate async consumer — never on the hot path.
// Superseded entries are linked, not deleted (data-model §06.3).
// ---------------------------------------------------------------------------

type RiskSignalCache struct {
	RiskSignalID string     `json:"risk_signal_id"`
	PrincipalID  string     `json:"principal_id"`
	TenantID     string     `json:"tenant_id"`
	SignalType   SignalType `json:"signal_type"`
	SignalValue  int        `json:"signal_value"`
	SignalSource string     `json:"signal_source"`
	ValidFrom    time.Time  `json:"valid_from"`
	ValidTo      time.Time  `json:"valid_to"`
	SupersededBy *string    `json:"superseded_by"` // FK to newer record
	CreatedAt    time.Time  `json:"created_at"`
}

// ---------------------------------------------------------------------------
// IdentityContextEnvelope
//
// The signed JWT payload (Q2 resolution — independently verifiable by any
// downstream service). All six dimensions are REQUIRED. Partial envelopes
// are a design-time error — never construct one with zero-values.
// ---------------------------------------------------------------------------

type IdentityContextEnvelope struct {
	// JWT standard fields
	JTI string `json:"jti"`
	ISS string `json:"iss"`
	AUD string `json:"aud"`
	IAT int64  `json:"iat"`
	EXP int64  `json:"exp"`

	// Dimension 1 — authenticated principal
	Principal PrincipalClaims `json:"principal"`

	// Dimension 2 — tenant
	TenantID string `json:"tenant_id"`

	// Dimension 3 — active legal entity
	LegalEntityID string `json:"legal_entity_id"`

	// Dimension 4 — role profile
	RoleProfile RoleProfileClaims `json:"role_profile"`

	// Dimension 5 — delegated authority
	DelegatedAuthority []DelegatedAuthorityClaim `json:"delegated_authority"`

	// Dimension 6 — session trust posture
	SessionTrustPosture SessionTrustClaims `json:"session_trust_posture"`

	// SupportContextID is present only when this session was issued under a
	// VERIFIED support elevation.
	//
	// Until this claim existed, a support-elevated session was recorded in
	// session_contexts and then indistinguishable from an ordinary one to
	// every service that consumed the envelope. §1 requires emergency
	// elevation to be "scoped, time-limited, independently approved, fully
	// evidenced" — a downstream service that cannot see the elevation can
	// neither scope to it nor evidence it, so the guarantee stopped at this
	// service's own database.
	//
	// omitempty is load-bearing. An ordinary session carries no such key at
	// all, so a consumer's "is this support traffic?" is a presence check that
	// cannot be satisfied by a zero value.
	SupportContextID *string `json:"support_context_id,omitempty"`

	// SourceChannel is §4's server-resolved source channel, when this service
	// could establish it (a verified client mapping, or the principal's own
	// type). gateway-auth-svc stamps X-Source-Channel from it on every request,
	// so downstream services read a verified channel instead of the client's
	// header. Empty when only an assertion was available.
	SourceChannel string `json:"source_channel,omitempty"`

	// AuthTime is when the person last authenticated (OIDC auth_time, Unix
	// seconds): the password login, or a later TOTP step-up. NOT iat, which is
	// when this envelope was minted and moves on every resolve.
	// authorization-svc's session step-up and gateway-auth-svc's
	// X-Authn-Age-Seconds both read it (ZS-IAM-001 §3 "Reauthentication age",
	// §13 step-up).
	AuthTime int64 `json:"auth_time,omitempty"`

	// AMR is the authentication methods behind AuthTime (RFC 8176): ["pwd"]
	// after a password, ["pwd","otp"] after a TOTP step-up. MFAVerified on the
	// trust posture is the same fact as a boolean.
	AMR []string `json:"amr,omitempty"`

	// AuthorizedParty is the verified OAuth client the person signed in through
	// (OIDC azp). Carried so a step-up re-issue keeps the verified channel.
	AuthorizedParty string `json:"azp,omitempty"`

	// SID is the login session this envelope descends from (OIDC sid). A
	// relying party's revocation check (POST /v1/context/session/introspect)
	// answers inactive once it ends (AU-01).
	SID string `json:"sid,omitempty"`

	// Cnf binds the envelope to a DPoP key or a client certificate (RFC 7800 /
	// 9449 / 8705, AU-27). A relying party refuses it without the proof.
	Cnf *Confirmation `json:"cnf,omitempty"`

	// Act names the workload that exchanged this envelope for a narrower
	// audience on the person's behalf (RFC 8693, AU-12).
	Act *Actor `json:"act,omitempty"`

	// Propagation
	CorrelationID string `json:"correlation_id"`
	SchemaVersion string `json:"schema_version"`
}

type PrincipalClaims struct {
	PrincipalID   string        `json:"principal_id"`
	TenantID      string        `json:"tenant_id"`
	PrincipalType PrincipalType `json:"principal_type"`
	DisplayName   string        `json:"display_name"`
}

type RoleProfileClaims struct {
	RoleAssignments     []RoleAssignmentClaim `json:"role_assignments"`
	PermissionBundleIDs []string              `json:"permission_bundle_ids"`
}

type RoleAssignmentClaim struct {
	RoleID        string  `json:"role_id"`
	LegalEntityID *string `json:"legal_entity_id"`
}

type DelegatedAuthorityClaim struct {
	DelegatedAuthorityID string             `json:"delegated_authority_id"`
	DelegatorPrincipalID string             `json:"delegator_principal_id"`
	ScopeType            ScopeType          `json:"scope_type"`
	LegalEntityID        *string            `json:"legal_entity_id"`
	AuthorityLimitType   AuthorityLimitType `json:"authority_limit_type"`
	AuthorityLimitValue  float64            `json:"authority_limit_value"`
}

type SessionTrustClaims struct {
	Posture           TrustPosture `json:"posture"`
	MFAVerified       bool         `json:"mfa_verified"`
	AdaptiveRiskScore int          `json:"adaptive_risk_score"`
	SessionContextID  string       `json:"session_context_id"`
	// AssuranceLevel is the session's authentication assurance (IAM §31
	// taxonomy): SINGLE_FACTOR, MFA, or PHISHING_RESISTANT after a WebAuthn
	// factor (AU-11).
	AssuranceLevel string `json:"assurance_level,omitempty"`
}

// Confirmation is the RFC 7800 cnf claim.
type Confirmation struct {
	JKT     string `json:"jkt,omitempty"`
	X5TS256 string `json:"x5t#S256,omitempty"`
}

// Actor is the RFC 8693 act claim.
type Actor struct {
	Subject string `json:"sub"`
}

// Assurance levels (IAM §3 / §31 session assurance taxonomy).
const (
	AssuranceSingleFactor      = "SINGLE_FACTOR"
	AssuranceMFA               = "MFA"
	AssurancePhishingResistant = "PHISHING_RESISTANT"
)

// ---------------------------------------------------------------------------
// Wire types (request/response)
// ---------------------------------------------------------------------------

type ResolveRequest struct {
	BearerToken   string `json:"bearer_token,omitempty"`
	SAMLAssertion string `json:"saml_assertion,omitempty"`
	LegalEntityID string `json:"legal_entity_id"`
	CorrelationID string `json:"correlation_id"`

	// ── Server-resolved fields ───────────────────────────────────────────────
	//
	// json:"-" is the whole point. These are part of the request as the
	// RESOLVER sees it, but a client must never be able to set them, and the
	// spec's second refinement is explicit: "Tenant, entity, book, jurisdiction,
	// residency and effective policy are server-resolved. Client hints are
	// never authoritative."
	//
	// Tagging them unmarshalable makes that a property of the type rather than
	// a rule someone has to remember at each decode site. A client that posts
	// an ingress_source in its body has it silently ignored, which is the
	// correct handling of a field it has no business supplying.

	// IngressSource is the canonical ingress identifier the request arrived
	// on, filled by the handler from CanonicalIngress.
	IngressSource string `json:"-"`

	// Environment is this deployment's tier, filled from config.
	Environment Environment `json:"-"`

	// SupportContextID is set by the handler when the caller is operating
	// under a live support elevation, so every session issued during support
	// is attributable to the grant that allowed it.
	//
	// It arrives on X-Support-Context-Id, which is CLIENT-SUPPLIED. The
	// resolver verifies it against the grant register before the session is
	// attributed to it — see Resolver.verifySupportContext. Being on this
	// struct means "the caller asserted this", never "this is true".
	SupportContextID *string `json:"-"`

	// ── Canonical envelope facts, carried through to the decision evidence ───
	//
	// §4 lists source channel among the server-resolved context and workload
	// identity among the required source inputs, and §4's evidence row wants
	// "correlation/causation IDs". All three were parsed by the envelope
	// middleware and then discarded. They are filled by the handler from the
	// resolved envelope, never from the body — hence json:"-" like the rest.

	// SourceChannel is the channel the request arrived on (api, web, mobile,
	// batch, system).
	SourceChannel string `json:"-"`

	// WorkloadID is the calling workload identity where one was presented.
	// Empty for ordinary user traffic.
	WorkloadID string `json:"-"`

	// DPoPJKT is the thumbprint of a DPoP proof the handler verified on this
	// request (RFC 9449); a DPoP-bound access token resolves only with it.
	DPoPJKT string `json:"-"`

	// CausationID names the event or command that caused this one. Distinct
	// from CorrelationID: correlation groups a story, causation is the edge
	// between two steps of it.
	CausationID string `json:"-"`
}

type ResolveResponse struct {
	EnvelopeJWT string `json:"envelope_jwt"`
}

type GetSessionResponse struct {
	EnvelopeJWT string `json:"envelope_jwt"`
}

type InvalidateSessionRequest struct {
	Reason InvalidationReason `json:"reason"`
}

type UpdateStatusRequest struct {
	Status PrincipalStatus `json:"status"`
	Reason string          `json:"reason,omitempty"`
}

// ---------------------------------------------------------------------------
// Authentication  (the credential exchange that precedes resolution)
// ---------------------------------------------------------------------------

// AuthenticateRequest is a human presenting a password.
//
// TenantID is mandatory rather than derived from the email address. Every
// store method on this service takes a tenant scope because the tables enforce
// RLS against app.tenant_id, and a global email lookup would have to run
// unscoped — reading across every tenant's principals to decide which tenant
// the caller belongs to. That is precisely the query RLS exists to prevent, so
// the caller names its tenant and the lookup stays inside it. A console knows
// its own tenant; a caller that does not is not yet in a position to
// authenticate.
type AuthenticateRequest struct {
	TenantID      string `json:"tenant_id"`
	Email         string `json:"email"`
	Password      string `json:"password"`
	CorrelationID string `json:"correlation_id"`

	// ClientID and ClientSecret authenticate the OAuth client the person is
	// signing in through (the console's server tier), so the token can carry a
	// VERIFIED azp and the session a verified source channel (Group 1 register
	// R-1). Optional unless IDP_CLIENT_AUTH=required. A client_id that is
	// presented must verify: a wrong secret is refused, never downgraded to
	// "no client".
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
}

// AuthenticateResponse carries the IdP-shaped bearer token that
// POST /v1/context/resolve accepts.
//
// This is NOT the identity envelope and confers no access on its own: it
// attests "this human proved possession of this principal's password" and
// nothing else. The caller exchanges it for an envelope by calling
// /v1/context/resolve with a legal_entity_id, which is where tenant lifecycle,
// entity scope, role profile, delegated authority and trust posture are
// actually resolved. Keeping the two steps separate is what stops a password
// from being sufficient to act.
type AuthenticateResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
	PrincipalID string `json:"principal_id"`
	TenantID    string `json:"tenant_id"`
	// MFARequired reports that the principal must complete a second factor
	// before its trust posture can reach MFA_VERIFIED. Advisory:
	// authorization-svc, not this service, decides whether a posture is
	// sufficient for an action.
	//
	// Still FALSE: login itself is password-baseline (ZS-IAM-001 §3, "where
	// permitted by tenant policy"). The second factor is demanded where the
	// standard demands it, before a privileged session: POST
	// /v1/authenticate/step-up, which authorization-svc's session routes
	// require.
	MFARequired bool `json:"mfa_required"`

	// MFAEnrolled reports that the principal holds an ACTIVE TOTP factor, so a
	// client can offer step-up rather than enrolment.
	MFAEnrolled bool `json:"mfa_enrolled"`

	// AuthTime is when this authentication happened (Unix seconds). It travels
	// on the token, then on the envelope, as auth_time.
	AuthTime int64 `json:"auth_time"`

	// AMR lists the authentication methods behind the token (RFC 8176).
	AMR []string `json:"amr"`
}

// TokenGrant is everything a minted IdP token asserts. A struct rather than a
// growing parameter list so a new claim cannot be dropped by a caller that
// passes positional values.
type TokenGrant struct {
	Subject  string
	TenantID string
	// MFADone is true only after a second factor was verified (step-up).
	MFADone bool
	// AuthTime is when this authentication happened. Zero means now.
	AuthTime time.Time
	// AMR is the methods behind it (RFC 8176).
	AMR []string
	// ClientID is the VERIFIED OAuth client (azp). Empty when none
	// authenticated.
	ClientID string
	// SID is the login session (auth_sessions) the token belongs to.
	SID string
	// CnfJKT binds the token to a DPoP key; "" for a bearer token.
	CnfJKT string
	// Scope is the granted OAuth scope (space-separated).
	Scope string
	// AssuranceLevel is SINGLE_FACTOR, MFA or PHISHING_RESISTANT.
	AssuranceLevel string
}

// StepUpRequest is POST /v1/authenticate/step-up: the current session's
// envelope travels in Authorization, the one-time code in the body.
type StepUpRequest struct {
	Code          string `json:"code"`
	CorrelationID string `json:"correlation_id"`
}

// TOTPEnrollment is returned exactly once, by POST /v1/mfa/totp/enroll. The
// secret is never readable again: it is stored encrypted and decrypted only to
// compute a code.
type TOTPEnrollment struct {
	FactorID   string `json:"factor_id"`
	Secret     string `json:"secret"`
	OTPAuthURI string `json:"otpauth_uri"`
	Algorithm  string `json:"algorithm"`
	Digits     int    `json:"digits"`
	Period     int    `json:"period"`
	Status     string `json:"status"`
}

// MFAFactor is a factor as listed to its owner or an administrator. It never
// carries secret material, encrypted or otherwise.
type MFAFactor struct {
	FactorID       string     `json:"factor_id"`
	PrincipalID    string     `json:"principal_id"`
	Type           string     `json:"type"`
	Status         string     `json:"status"`
	CreatedAt      time.Time  `json:"created_at"`
	ActivatedAt    *time.Time `json:"activated_at,omitempty"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
	RetiredReason  *string    `json:"retired_reason,omitempty"`
	FailedAttempts int        `json:"failed_attempts"`
	LockedUntil    *time.Time `json:"locked_until,omitempty"`
}

// ErrTOTPReplayed is a code whose time step was already accepted for the
// factor (or the factor changed state under the request). It is refused like a
// wrong code: a replayed code is exactly what an observer of the real one
// would send.
var ErrTOTPReplayed = errors.New("totp code already used")

// TOTPAcceptance records a verified code: the step it matched, and whether it
// activates a PENDING factor (enrolment) rather than authenticating with an
// ACTIVE one (step-up).
type TOTPAcceptance struct {
	FactorID      string
	PrincipalID   string
	TenantID      string
	Step          int64
	Activate      bool
	Action        string
	CorrelationID string
}

// TOTPFactorSecret is a TOTP factor as the store hands it to the MFA service:
// the secret still encrypted. No JSON tags, so it cannot be serialised by
// accident.
type TOTPFactorSecret struct {
	FactorID       string
	PrincipalID    string
	TenantID       string
	Status         string
	Ciphertext     string
	KeyID          string
	LastUsedStep   *int64
	FailedAttempts int
	LockedUntil    *time.Time
}

// PrincipalCredential is the stored password material for one principal.
// SecretHash is a PHC-encoded argon2id digest and is never serialised — the
// struct carries no JSON tags for exactly that reason.
type PrincipalCredential struct {
	CredentialID        string
	PrincipalID         string
	TenantID            string
	CredentialType      string
	SecretHash          string
	Algorithm           string
	Status              string
	FailedAttemptCount  int
	LockedUntil         *time.Time
	LastAuthenticatedAt *time.Time
}

// LockedUntilUnlocked is the locked_until written for a password lock that
// only an administrator lifts (AUTH_LOCK_UNTIL_UNLOCKED, 11 Dec 2026). A
// far-future time rather than 'infinity': pgx cannot scan 'infinity' into the
// *time.Time the credential lookup reads, and a real timestamp keeps every
// existing `locked_until > now` check correct.
var LockedUntilUnlocked = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// PasswordRefusal is a refused password that the sign-in page may explain:
// how many wrong tries are left before the lock, or that the account is
// locked. It is returned only for a real account with a password; an unknown
// email gets the plain error, so nothing here is invented for it.
//
// Error() is the cause's message ("invalid credentials"), so the JSON route
// /v1/authenticate answers exactly as before.
//
// ENUMERATION NOTE (user's decision, 11 Dec 2026): because an unknown email
// never gets a countdown, a 3rd wrong try that shows one reveals that the
// account exists. This departs from doc 05 §10.4 "enumeration resistance";
// the user accepted it for the warning.
type PasswordRefusal struct {
	// AttemptsLeft is the wrong tries left before the lock (0 when Locked).
	AttemptsLeft int
	// Locked is true when the account is locked, by this try or before it.
	Locked bool
	// Cause is the sentinel callers match with errors.Is.
	Cause error
}

func (r *PasswordRefusal) Error() string {
	if r.Cause != nil {
		return r.Cause.Error()
	}
	return "invalid credentials"
}

func (r *PasswordRefusal) Unwrap() error { return r.Cause }

// CredentialStatus values. A RETIRED credential is kept rather than deleted so
// a rotation leaves a trail (doctrine §2.11).
const (
	CredentialStatusActive  = "ACTIVE"
	CredentialStatusRetired = "RETIRED"
)

// Credential types. A TOTP factor is another principal_credentials row, as
// 000004 anticipated, holding an encrypted secret instead of a digest.
const (
	CredentialTypePassword = "PASSWORD"
	CredentialTypeTOTP     = "TOTP"
	// CredentialTypeWebAuthn is a passkey / security key (webauthn_credentials,
	// AU-11). It is the factor_type its events carry.
	CredentialTypeWebAuthn = "WEBAUTHN"
)

// CredentialStatusPending is a TOTP factor generated but not yet proven: it
// grants nothing until a code from it verifies.
const CredentialStatusPending = "PENDING"

// Authentication method references (RFC 8176), carried as amr.
const (
	AMRPassword = "pwd"
	AMROTP      = "otp"
	// AMRHardwareKey is a WebAuthn/passkey assertion (RFC 8176 "hwk").
	AMRHardwareKey = "hwk"
	// AMRFederated is a login delegated to an enterprise IdP (OIDC or SAML).
	AMRFederated = "fed"
	// AMRMFA marks that more than one factor was used (RFC 8176 "mfa").
	AMRMFA = "mfa"
)

// AssuranceFor derives the assurance level from authentication methods.
func AssuranceFor(amr []string) string {
	has := map[string]bool{}
	for _, m := range amr {
		has[m] = true
	}
	switch {
	case has[AMRHardwareKey]:
		return AssurancePhishingResistant
	case has[AMROTP] || has[AMRMFA]:
		return AssuranceMFA
	default:
		return AssuranceSingleFactor
	}
}

// ErrPrincipalNotFound is returned when a principal does not exist in the caller's tenant scope.
var ErrPrincipalNotFound = errors.New("principal not found")

// EntityScope is what Dimension 3 resolves about a legal entity: whether the
// principal's tenant may act as it, and the residency policy it carries.
//
// The residency policy arrives on the same response as the authorization
// answer, so returning a bare bool meant re-fetching it or — as was the case —
// dropping it and persisting an empty value into every SessionContext.
type EntityScope struct {
	Authorized            bool
	DataResidencyPolicyID string
}

// ErrSessionNotFound is returned when a session does not exist, has expired, or
// belongs to another tenant — the three are deliberately one answer, because
// distinguishing "wrong tenant" from "no such session" confirms the id exists.
//
// Separate from a store failure so the handler can answer 404 for absence and
// 503 for "we could not tell". Reporting an unreachable store as "not found"
// would send an operator looking at session expiry for a database outage — the
// same category error the authenticator's ErrAuthUnavailable exists to avoid.
var ErrSessionNotFound = errors.New("session not found or expired")

// ErrCredentialNotFound is returned when a principal exists but holds no
// active credential of the requested type.
//
// Callers must not surface this to a client as distinct from a wrong password.
// A client that can tell "no such account" from "wrong password" is a client
// that can enumerate every account on the platform one request at a time.
var ErrCredentialNotFound = errors.New("credential not found")

// VerifiedClaims is the parsed output of a verified IdP token.
type VerifiedClaims struct {
	Subject  string
	TenantID string
	MFADone  bool
	// AuthTime is when the person authenticated: the token's auth_time, or
	// its iat for a token minted before auth_time existed.
	AuthTime time.Time
	// AMR is the token's authentication methods (RFC 8176).
	AMR []string
	// ClientID is the IdP token's azp: the OAuth client the person signed in
	// through (the web console, the mobile app). Verified with the token, so
	// the channel derived from it is a fact, not an assertion.
	ClientID string
	// SID is the login session the token belongs to (OIDC sid). Ending it
	// (logout, refresh-token reuse, deprovisioning) ends every envelope
	// resolved from it.
	SID string
	// CnfJKT is the DPoP key the token is bound to (RFC 9449 §6), "" for a
	// bearer token. The envelope resolved from it carries the same binding.
	CnfJKT string
	// AssuranceLevel is SINGLE_FACTOR, MFA or PHISHING_RESISTANT.
	AssuranceLevel string
	JTI            string
	ExpiresAt      time.Time
	// Scope is the OAuth scope the token was granted.
	Scope string
}

// ErrAuthorizationDenied is returned when the caller is not authorized for the requested action.
var ErrAuthorizationDenied = errors.New("authorization denied")

// ErrAuthorizationServiceUnavailable is returned when authorization-svc cannot be reached.
var ErrAuthorizationServiceUnavailable = errors.New("authorization service unavailable")

// ErrUnknownPrincipal is returned when a projected role assignment names a
// principal this service has never seen. principal_role_assignments has a
// foreign key to principals; such a principal cannot hold a session here, so
// there is nothing for the projection to serve and the event is skipped.
var ErrUnknownPrincipal = errors.New("principal not known to identity-context-svc")

// ---------------------------------------------------------------------------
// AuthenticationEvent  (data-model §06.2 — IC-2 console read model)
//
// Append-only log of every authentication outcome in the tenant. Backs
// GET /v1/authentication-events (Sign-in events tab).
// ---------------------------------------------------------------------------

type AuthenticationEvent struct {
	EventID        string    `json:"event_id"`
	TenantID       string    `json:"tenant_id"`
	PrincipalID    string    `json:"principal_id"`
	EventType      string    `json:"event_type"`
	Outcome        string    `json:"outcome"`
	AssuranceLevel string    `json:"assurance_level,omitempty"`
	SourceIP       string    `json:"source_ip,omitempty"`
	UserAgent      string    `json:"user_agent,omitempty"`
	OccurredAt     time.Time `json:"occurred_at"`
	CorrelationID  string    `json:"correlation_id,omitempty"`
	// Details carries the decision basis (e.g. {"basis":"bad_password"}).
	Details json.RawMessage `json:"details,omitempty"`
}

// ---------------------------------------------------------------------------
// IdentityLink  (data-model §06.2 — IC-3 subject merge / federation links)
//
// Binds an external IdP subject (OIDC sub, SAML NameID) to a local principal
// within a tenant. Backs GET /v1/subjects/{id}/links and the merge path.
// ---------------------------------------------------------------------------

type IdentityLink struct {
	LinkID      string `json:"link_id"`
	TenantID    string `json:"tenant_id"`
	PrincipalID string `json:"principal_id"`
	// Source is the store the binding lives in: "federation_link" (INT-10
	// connection, SCIM / JIT / admin) or "federated_identity" (auth-plane
	// identity provider login).
	Source string `json:"source"`
	// IdentityProvider is the federation connection or identity provider id.
	IdentityProvider string     `json:"identity_provider"`
	Issuer           string     `json:"issuer,omitempty"`
	ProviderSubject  string     `json:"provider_subject"`
	Status           string     `json:"status"`
	LinkedBy         string     `json:"linked_by,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	LastLoginAt      *time.Time `json:"last_login_at,omitempty"`
}

// ---------------------------------------------------------------------------
// MergeDuplicateIdentityRequest  (ORG-1 subject merge)
//
// POST /v1/subjects/{survivor_id}/merge retires duplicate_id into the
// survivor. The caller's step-up comes from its verified envelope, never from
// the body; If-Match carries the duplicate's record version.
// ---------------------------------------------------------------------------

type MergeDuplicateIdentityRequest struct {
	DuplicateID string `json:"duplicate_id"`
	Reason      string `json:"reason"`
}
