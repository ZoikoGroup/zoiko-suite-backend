// Package domain contains the authoritative domain types for
// secret-vault-integration-svc.
//
// This service never stores an actual secret value — only policy
// metadata (who may access what), lease metadata (who was granted
// access and when it expires), and audit records (every request,
// grant, denial, revocation, and rotation). Real secret material lives
// behind the VaultBackend interface (internal/vault), never in these
// structs or in Postgres. See context.md §1 and §7.6.
//
// All type/status discriminator fields are plain strings — no Go enums,
// iota, or switch/case branches in validation logic. New secret_class or
// event_type values are added via data only (context.md §2).
package domain

import (
	"encoding/json"
	"time"
)

// SecretPolicy is the authoritative named container for a vault
// integration policy. It owns no access-rule content itself — that
// lives on its SecretPolicyVersion rows. No soft-delete, no
// UPDATE/DELETE: a policy row is immutable once created.
type SecretPolicy struct {
	SecretPolicyID string `json:"secret_policy_id"`

	// SecretClass is data-driven (context.md §2): DATABASE_CREDENTIAL,
	// INTEGRATION_TOKEN, BANK_CREDENTIAL, ESIGNATURE_CREDENTIAL,
	// PRIVATE_KEY, ENCRYPTION_MATERIAL_REFERENCE, API_SIGNING_SECRET,
	// SERVICE_TO_SERVICE_TRUST_MATERIAL.
	SecretClass string `json:"secret_class"`

	// SecretPath is the opaque reference in the underlying vault
	// backend — never the secret value itself. This is the table's
	// unique natural key on its own (context.md §7.1's design
	// correction — not (secret_class, secret_path)).
	SecretPath string `json:"secret_path"`

	CreatedAt            time.Time `json:"created_at"`
	CreatedByPrincipalID string    `json:"created_by_principal_id"`
	DataClassification   string    `json:"data_classification"`
}

// SecretPolicyVersion is an effective-dated, state-machined access-rule
// record scoped to a policy and optionally a tenant/legal entity.
//
// No UPDATE/DELETE: a change is always either a new DRAFT version or a
// version_status transition (DRAFT -> ACTIVE -> SUPERSEDED, or -> RETIRED).
type SecretPolicyVersion struct {
	SecretPolicyVersionID string `json:"secret_policy_version_id"`
	SecretPolicyID        string `json:"secret_policy_id"`

	// TenantID nil means this version applies globally.
	TenantID *string `json:"tenant_id"`
	// LegalEntityID nil means this version applies to the whole tenant
	// (or globally, if TenantID is also nil).
	LegalEntityID *string `json:"legal_entity_id"`

	// AllowedWorkloadIDs is a JSON array of workload/service/principal
	// identifiers permitted to broker this secret in this scope.
	AllowedWorkloadIDs json.RawMessage `json:"allowed_workload_ids"`

	MaxLeaseDurationSeconds int `json:"max_lease_duration_seconds"`

	EffectiveFrom time.Time  `json:"effective_from"`
	EffectiveTo   *time.Time `json:"effective_to"`

	// VersionStatus: DRAFT | ACTIVE | SUPERSEDED | RETIRED.
	VersionStatus string `json:"version_status"`

	CreatedAt            time.Time `json:"created_at"`
	CreatedByPrincipalID string    `json:"created_by_principal_id"`
	// RecordVersion is the optimistic-concurrency token (migration 000007).
	RecordVersion int64 `json:"record_version"`
}

// ApplicableSecretPolicyVersion is a SecretPolicyVersion enriched with
// its owning policy's SecretClass/SecretPath. Returned by the "get
// applicable secret policy set" query and used internally by the broker
// to resolve a request without a second round trip.
type ApplicableSecretPolicyVersion struct {
	SecretPolicyVersion
	SecretClass string `json:"secret_class"`
	SecretPath  string `json:"secret_path"`
	// RotationIntervalSeconds and NextRotationAt are the version's automated
	// rotation schedule (secret_rotation_schedules), absent when the version is
	// not scheduled. Read-only: set when the version is created
	// (rotation_interval_seconds) and moved by each rotation. Exposed 28 Dec
	// 2026 so the console shows the real due date instead of a guessed target.
	RotationIntervalSeconds *int       `json:"rotation_interval_seconds,omitempty"`
	NextRotationAt          *time.Time `json:"next_rotation_at,omitempty"`
}

// SecretLease is a durable grant record — effective-dated and revocable,
// never hard-deleted. Only ever created for a real grant; denials never
// become leases (see SecretAccessAuditLog).
type SecretLease struct {
	LeaseID string `json:"lease_id"`

	// RequestID is caller-supplied and is the idempotency/dedup key.
	RequestID string `json:"request_id"`

	SecretPolicyVersionID string `json:"secret_policy_version_id"`

	// Denormalized from the resolved policy at grant time.
	SecretClass string `json:"secret_class"`
	SecretPath  string `json:"secret_path"`

	RequestedByPrincipalID string  `json:"requested_by_principal_id"`
	TenantID               *string `json:"tenant_id"`
	LegalEntityID          *string `json:"legal_entity_id"`

	// Status: GRANTED | EXPIRED | REVOKED.
	Status string `json:"status"`

	GrantedAt time.Time  `json:"granted_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`

	CorrelationID string    `json:"correlation_id"`
	CreatedAt     time.Time `json:"created_at"`
	// RecordVersion is the optimistic-concurrency token (migration 000007).
	RecordVersion int64 `json:"record_version"`
}

// SharedSecretException is one registered, evidence-backed, time-boxed
// exception that makes a secret material reachable outside normal
// workload access rules (context.md §9 "shared-secret exception
// register"). Integrity-chain protected against tampering. Status:
// ACTIVE | REVOKED | EXPIRED.
type SharedSecretException struct {
	ExceptionID string `json:"exception_id"`

	// SecretPath is the opaque reference in the underlying vault backend
	// that the exception unlocks.
	SecretPath string `json:"secret_path"`

	// Reason is a short human-readable justification, required at
	// creation.
	Reason string `json:"reason"`

	// EvidenceReference is a link/pointer to the evidence artifact that
	// authorizes this exception (ticket, incident record). Required.
	EvidenceReference string `json:"evidence_reference"`

	// ApprovedByPrincipalID is the operator that registered the exception.
	ApprovedByPrincipalID string `json:"approved_by_principal_id"`

	// TenantID is nil for a global exception. Tenant-scoped rows are only
	// visible/legible to that tenant.
	TenantID *string `json:"tenant_id"`

	ExpiresAt time.Time `json:"expires_at"`
	Status    string    `json:"status"`

	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at"`
	RevokedBy *string    `json:"revoked_by"`
	// RecordVersion is the optimistic-concurrency token (migration 000007).
	RecordVersion int64 `json:"record_version"`
}

// DueRotation is one rotation due now: a scheduled secret policy version
// whose next_rotation_at has passed.
type DueRotation struct {
	SecretPolicyID        string `json:"secret_policy_id"`
	SecretPolicyVersionID string `json:"secret_policy_version_id"`
	SecretPath            string `json:"secret_path"`
	SecretClass           string `json:"secret_class"`
	// TenantID is the due version's own tenant (nil for a global version).
	// The automatic rotation is filed under it: audit row and event alike.
	TenantID        *string `json:"tenant_id,omitempty"`
	IntervalSeconds int     `json:"interval_seconds"`
	// NextRotationAt is the due time as listed; the sweeper claims the row
	// against it (compare-and-swap) and derives its request id from it.
	NextRotationAt time.Time `json:"next_rotation_at"`
}

// SecretAccessAuditLog is one immutable evidence record of a request,
// grant, denial, revocation, or rotation. Append-only — no UPDATE, no
// DELETE, ever, same guarantee as governance-decision-log-svc's
// GovernanceDecision.
type SecretAccessAuditLog struct {
	AuditLogID string `json:"audit_log_id"`

	// EventType: REQUESTED | GRANTED | DENIED | REVOKED | ROTATED.
	EventType string `json:"event_type"`

	SecretClass string `json:"secret_class"`
	SecretPath  string `json:"secret_path"`

	// RequestedByPrincipalID is the SUBJECT of this record: the principal
	// whose access to the material the entry concerns.
	RequestedByPrincipalID string `json:"requested_by_principal_id"`

	// ActedByPrincipalID is the ACTOR: the authenticated caller that
	// performed the act. Equal to RequestedByPrincipalID for
	// REQUESTED/GRANTED/DENIED, where subject and actor are the same
	// principal, and genuinely different for REVOKED — an operator ending
	// somebody else's lease. Nil only on rows written before migration
	// 000004, which never captured it.
	ActedByPrincipalID *string `json:"acted_by_principal_id"`

	TenantID      *string `json:"tenant_id"`
	LegalEntityID *string `json:"legal_entity_id"`

	// LeaseID is nil for REQUESTED/DENIED — nothing was granted to
	// reference.
	LeaseID *string `json:"lease_id"`

	// SecretPolicyVersionID is nil for DENIED when no policy existed at
	// all for that path/scope.
	SecretPolicyVersionID *string `json:"secret_policy_version_id"`

	// RequestID is only populated (and only deduped) for ROTATED
	// entries — see Store.Rotate's doc comment.
	RequestID *string `json:"request_id"`

	OutcomeDetail string    `json:"outcome_detail"`
	CorrelationID string    `json:"correlation_id"`
	RecordedAt    time.Time `json:"recorded_at"`
}

// ── params ───────────────────────────────────────────────────────────────────

// CreateSecretPolicyParams holds input parameters for creating a secret
// policy.
type CreateSecretPolicyParams struct {
	SecretPolicyID       string
	SecretClass          string
	SecretPath           string
	CreatedByPrincipalID string
	DataClassification   string
}

// CreateSecretPolicyVersionParams holds input parameters for creating a
// secret policy version. New versions are always created in DRAFT status.
type CreateSecretPolicyVersionParams struct {
	SecretPolicyVersionID   string
	SecretPolicyID          string
	TenantID                *string
	LegalEntityID           *string
	AllowedWorkloadIDs      []byte
	MaxLeaseDurationSeconds int
	EffectiveFrom           time.Time
	EffectiveTo             *time.Time
	CreatedByPrincipalID    string
	// RotationIntervalSeconds, when > 0, schedules this version for
	// automated material rotation every interval (Gap 5a).
	RotationIntervalSeconds int
}

// ListSharedSecretExceptionsFilter holds input parameters for listing the
// shared-secret exception register.
type ListSharedSecretExceptionsFilter struct {
	TenantID   *string
	Status     string // "" means all statuses.
	SecretPath string
}

// BrokerParams holds input parameters for POST /v1/secrets/broker.
type BrokerParams struct {
	RequestID              string
	SecretPath             string
	TenantID               *string
	LegalEntityID          *string
	RequestedByPrincipalID string
	CorrelationID          string
}

// BrokerResult is the outcome of a broker request — always returned,
// whether granted or denied, so the handler can respond and log
// consistently regardless of outcome.
type BrokerResult struct {
	Granted    bool
	Lease      *SecretLease
	LeaseToken string
}

// RotateParams holds input parameters for
// POST /v1/secret-policies/{id}/rotate.
type RotateParams struct {
	RequestID            string
	SecretPolicyID       string
	CorrelationID        string
	RotatedByPrincipalID string
}

// CreateLeaseParams holds input parameters for inserting a granted lease.
type CreateLeaseParams struct {
	RequestID              string
	SecretPolicyVersionID  string
	SecretClass            string
	SecretPath             string
	RequestedByPrincipalID string
	TenantID               *string
	LegalEntityID          *string
	ExpiresAt              time.Time
	CorrelationID          string
}

// RecordAuditEntryParams holds input parameters for a single append-only
// audit log write.
type RecordAuditEntryParams struct {
	EventType              string
	SecretClass            string
	SecretPath             string
	RequestedByPrincipalID string
	// ActedByPrincipalID is the authenticated caller performing the act.
	// Leave nil only where there is genuinely no actor to name; every
	// handler in this service has one.
	ActedByPrincipalID    *string
	TenantID              *string
	LegalEntityID         *string
	LeaseID               *string
	SecretPolicyVersionID *string
	RequestID             *string
	OutcomeDetail         string
	CorrelationID         string
}

// ── errors ───────────────────────────────────────────────────────────────────

// ErrSecretPolicyNotFound is returned when a secret_policy_id does not exist.
var ErrSecretPolicyNotFound = errorString("secret policy not found")

// ErrSecretPolicyVersionNotFound is returned when a
// secret_policy_version_id does not exist.
var ErrSecretPolicyVersionNotFound = errorString("secret policy version not found")

// ErrLeaseNotFound is returned when a lease_id does not exist.
var ErrLeaseNotFound = errorString("secret lease not found")

// ErrInvalidTransition is returned when a version_status or lease status
// transition is illegal per the state machine.
var ErrInvalidTransition = errorString("invalid status transition")

// ErrConflict is returned when an idempotent creation request matches an
// existing record's dedup key but has differing attributes (409 Conflict).
var ErrConflict = errorString("conflict: record already exists with differing attributes")

// ErrStoreUnavailable is returned when the database cannot be reached.
// Callers must fail-closed — treat as unavailable, never as "not found"
// or, worse, as an implicit grant.
var ErrStoreUnavailable = errorString("secret vault store unavailable")

// ErrSharedSecretExceptionNotFound is returned when an exception_id does
// not exist.
var ErrSharedSecretExceptionNotFound = errorString("shared secret exception not found")

// ErrSharedSecretExceptionExpired is returned when acting on an exception
// whose expires_at has passed.
var ErrSharedSecretExceptionExpired = errorString("shared secret exception expired")

// ErrRotationScheduleNotFound is returned when a secret_policy_version has
// no rotation schedule row.
var ErrRotationScheduleNotFound = errorString("rotation schedule not found")

// ErrVersionConflict is returned when an If-Match header specifies a record_version
// that no longer matches the current aggregate version.
var ErrVersionConflict = errorString("version conflict: the object has been modified since the expected version")

type errorString string

func (e errorString) Error() string { return string(e) }
