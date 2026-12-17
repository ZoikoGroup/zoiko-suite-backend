// Package domain contains the authoritative domain types for authorization-svc.
//
// role_scope_type, authorization_source_type, decision_outcome, and
// conflict_type are all plain strings — no Go enums, iota, or switch/case
// branches in validation logic. New values are added via data only, same
// doctrine as every other service in this platform. revocation_status IS a
// real (tiny) state machine: ACTIVE -> REVOKED, one-way, enforced in code.
package domain

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// Role is a tenant-scoped grantable role. No hard-delete: a role is
// deactivated via ActiveFlag, never removed — role assignments referencing
// it must remain resolvable for audit history.
type Role struct {
	RoleID   string `json:"role_id"`
	TenantID string `json:"tenant_id"`

	// RoleCode is a stable, human-readable identifier and the idempotent
	// creation dedup key (unique within a tenant) — DATA ONLY.
	RoleCode string `json:"role_code"`
	RoleName string `json:"role_name"`

	// RoleScopeType is data only (e.g. "TENANT", "LEGAL_ENTITY").
	RoleScopeType string `json:"role_scope_type"`

	ActiveFlag bool `json:"active_flag"`

	CreatedAt            time.Time `json:"created_at"`
	CreatedByPrincipalID string    `json:"created_by_principal_id"`
	// Version is bumped by the database on every change (migration 000022),
	// and an optional expected_version on a protected update is checked
	// against it. Each version's full state is kept in authz_config_history.
	Version int64 `json:"version"`
}

// PermissionBundle is the set of actions a Role grants. One role may own
// multiple bundles (e.g. versioned or split by domain); the evaluation
// engine unions every active bundle attached to a role.
type PermissionBundle struct {
	PermissionBundleID string    `json:"permission_bundle_id"`
	RoleID             string    `json:"role_id"`
	BundleCode         string    `json:"bundle_code"`
	PermittedActions   []string  `json:"permitted_actions"`
	ActiveFlag         bool      `json:"active_flag"`
	CreatedAt          time.Time `json:"created_at"`
	Version            int64     `json:"version"`
}

// PrincipalRoleAssignment grants a Role to a principal, effective-dated,
// scoped either to one legal entity or — when LegalEntityID is nil — to the
// whole tenant (only legal for a role whose RoleScopeType is "TENANT"; see
// Store.CreateRoleAssignment). No hard-delete: ending an assignment sets
// EffectiveTo, never removes the row — see Store.RevokeRoleAssignment.
type PrincipalRoleAssignment struct {
	PrincipalRoleAssignmentID string `json:"principal_role_assignment_id"`

	PrincipalID   string  `json:"principal_id"`
	RoleID        string  `json:"role_id"`
	LegalEntityID *string `json:"legal_entity_id"`
	BookID        *string `json:"book_id,omitempty"`
	OrgUnitID     *string `json:"org_unit_id,omitempty"`

	EffectiveFrom time.Time  `json:"effective_from"`
	EffectiveTo   *time.Time `json:"effective_to"`

	AssignedBy string    `json:"assigned_by"`
	CreatedAt  time.Time `json:"created_at"`

	// Maker-checker (000025). APPROVED grants; PENDING_APPROVAL, REJECTED
	// and EXPIRED grant nothing.
	ApprovalStatus    string     `json:"approval_status"`
	ApprovedBy        *string    `json:"approved_by,omitempty"`
	ApprovalReference *string    `json:"approval_reference,omitempty"`
	ApprovalDecidedAt *time.Time `json:"approval_decided_at,omitempty"`
	ApprovalExpiresAt *time.Time `json:"approval_expires_at,omitempty"`

	// Suspension (000038, ORG-06 SuspendAssignment). A suspended assignment
	// grants nothing until it is resumed; it stays on record either way.
	SuspendedAt      *time.Time `json:"suspended_at,omitempty"`
	SuspendedBy      *string    `json:"suspended_by,omitempty"`
	SuspensionReason *string    `json:"suspension_reason,omitempty"`
	// Version is bumped on every real change (000038, API-3).
	Version int64 `json:"version"`

	// Filled only when a list asks for usage (include_usage=true), for access
	// reviews (Authorization Standard §24 "Dormancy", "Orphan detection").
	// LastGrantedAt is the latest GRANTED decision whose basis names this
	// assignment's role for this principal; nil means none is on record.
	// PrincipalStatus is the subject's projected status (ACTIVE when no
	// status has ever been projected for them).
	LastGrantedAt   *time.Time `json:"last_granted_at,omitempty"`
	PrincipalStatus string     `json:"principal_status,omitempty"`
}

// AssignmentQuery is a paged assignment read. Limit is capped by the store;
// Offset pages past it, so a caller that needs every row can have them.
type AssignmentQuery struct {
	TenantID     string
	PrincipalID  string
	RoleID       string
	ActiveOnly   bool
	IncludeUsage bool
	Limit        int
	Offset       int
	// Keyset (API-4 cursor paging): order by assignment id and return the
	// rows after AfterID ("" = from the start), ignoring Offset. Stable under
	// concurrent inserts and deletes, unlike an offset.
	Keyset  bool
	AfterID string
}

// DelegatedAuthority grants a delegate principal the ability to act within
// the scope of the delegator's own grants. Revocation is a one-way state
// machine (ACTIVE -> REVOKED) — never deleted, never re-activated once
// revoked, matching the platform's evidentiary requirements around access.
type DelegatedAuthority struct {
	DelegatedAuthorityID string `json:"delegated_authority_id"`

	// TenantID is the tenant the delegation belongs to. NOT NULL in the schema
	// since 000006: a NULL tenant matches no policy, so such a row would be a
	// delegation that exists and can never grant anything.
	TenantID string `json:"tenant_id"`

	DelegatorPrincipalID string `json:"delegator_principal_id"`
	DelegatePrincipalID  string `json:"delegate_principal_id"`

	// ScopeType is data only (e.g. "FULL", "ACTION_SUBSET").
	ScopeType string `json:"scope_type"`
	// LegalEntityID is nil when the delegation applies across the whole
	// tenant rather than one entity.
	LegalEntityID *string `json:"legal_entity_id"`
	BookID        *string `json:"book_id,omitempty"`
	OrgUnitID     *string `json:"org_unit_id,omitempty"`

	// AuthorityLimitType/AuthorityLimitValue are optional (e.g. "AMOUNT_CAP" / "5000").
	AuthorityLimitType  *string `json:"authority_limit_type"`
	AuthorityLimitValue *string `json:"authority_limit_value"`

	// DelegatedActions is the subset of the delegator's authority this
	// delegation confers. Nil means the delegator's FULL authority, which is
	// what every row written before migration 000008 means.
	//
	// It exists because ScopeType has always accepted "ACTION_SUBSET" and
	// nothing ever read it: a delegation recorded as a subset conferred the
	// delegator's entire grant set anyway. The subset is intersected with the
	// delegator's LIVE grants at evaluation time, so a delegation can never
	// confer an action the delegator does not currently hold — see
	// Store.FindDelegatedActions.
	DelegatedActions []string `json:"delegated_actions,omitempty"`

	// SourceService and SourceDelegationID are set only on a row PROJECTED
	// from the authoritative Delegated Authority Service's authority.*
	// events. Both nil means the delegation was authored through this
	// service's own admin API.
	//
	// Doc 03 §9.3 names delegated-authority-svc as the owner of the concept
	// (tracker item 81), and this is how the two stop being rival write
	// models: that service remains authoritative, and this table is the
	// evaluation read-model /v1/authorize resolves against.
	SourceService      *string `json:"source_service,omitempty"`
	SourceDelegationID *string `json:"source_delegation_id,omitempty"`

	EffectiveFrom time.Time  `json:"effective_from"`
	EffectiveTo   *time.Time `json:"effective_to"`

	// RevocationStatus: ACTIVE | REVOKED. One-way transition.
	RevocationStatus string `json:"revocation_status"`

	CreatedAt time.Time `json:"created_at"`
}

// ── ABAC ─────────────────────────────────────────────────────────────────────

// ABACRule is one declared attribute condition guarding one action —
// evaluated as layer 5 of /v1/authorize, after RBAC, delegation, static SoD
// and own-object SoD have all already granted.
//
// DENY-ONLY. A rule can remove an action the earlier layers granted; it can
// never add one. That is what keeps the layers composable (RBAC answers "does
// the principal hold this", ABAC answers "may it be exercised here, now,
// against this") and it keeps a malformed rule narrowing access rather than
// widening it.
//
// The TABLE ships empty. Every concrete rule — which attribute, which
// threshold, which action — is a business decision this service has no
// standing to invent, so with no rows this layer is a no-op and /v1/authorize
// behaves exactly as it did before it existed. What is implemented here is the
// mechanism the spec assigns this service, not a guess at the policy.
type ABACRule struct {
	ABACRuleID string `json:"abac_rule_id"`

	// TenantID is nil for a rule that applies across every tenant — same
	// convention as SoDRule.TenantID.
	TenantID *string `json:"tenant_id"`

	// RuleCode is the stable identifier DecisionBasis names on a denial, so
	// the rule that caused it is findable from the log.
	RuleCode string `json:"rule_code"`

	// ActionType is the action this condition guards.
	ActionType string `json:"action_type"`

	// Effect is EffectRequire or EffectForbid — data only.
	Effect string `json:"effect"`

	// AttributeKey names the attribute the calling service sends in
	// /v1/authorize's `attributes` map.
	AttributeKey string `json:"attribute_key"`

	// Operator is data only; the evaluator implements the set named by
	// ABACOperators and refuses an unrecognised one at creation.
	Operator string `json:"operator"`

	// AttributeValue is the comparison operand, nil for the operators that
	// take none (exists / not_exists).
	AttributeValue *string `json:"attribute_value"`

	ActiveFlag           bool      `json:"active_flag"`
	CreatedAt            time.Time `json:"created_at"`
	CreatedByPrincipalID string    `json:"created_by_principal_id"`
	Version              int64     `json:"version"`

	RulePublication
}

// The two ABAC effects.
//
//	EffectRequire — the condition MUST hold, or the action is denied. An
//	                attribute the caller did not send therefore DENIES: a
//	                required condition that cannot be evaluated has not been
//	                satisfied, and treating absence as a pass would let any
//	                caller bypass a rule by omitting a JSON field.
//	EffectForbid  — the condition must NOT hold, or the action is denied. An
//	                absent attribute here PASSES, because a condition that
//	                cannot be met cannot be violated.
const (
	EffectRequire = "REQUIRE"
	EffectForbid  = "FORBID"
)

// ABACOperators is the set of comparison operators the evaluator implements.
//
// The column is VARCHAR and operators are data, same doctrine as
// role_scope_type and conflict_type — but unlike those, an operator has to be
// executed by code, so one the evaluator does not implement is refused when
// the rule is CREATED rather than discovered when a request is denied by it.
// The value is the number of operands the operator takes: 0 for the presence
// checks, 1 for everything else.
var ABACOperators = map[string]int{
	"eq":         1,
	"ne":         1,
	"in":         1,
	"not_in":     1,
	"lt":         1,
	"lte":        1,
	"gt":         1,
	"gte":        1,
	"contains":   1,
	"exists":     0,
	"not_exists": 0,
}

type CreateABACRuleParams struct {
	ABACRuleID string
	// TenantID is nil for a platform-wide rule, which the handler gates
	// behind the platform-scope grant.
	TenantID             *string
	RuleCode             string
	ActionType           string
	Effect               string
	AttributeKey         string
	Operator             string
	AttributeValue       *string
	CreatedByPrincipalID string
	// Reason is the maker's reason for the publication request (000036).
	Reason string
}

// SoDRule expresses a Separation-of-Duties conflict: a principal holding a
// grant for ActionA must not also be granted ActionB (within the same
// domain, optionally scoped to one jurisdiction).
type SoDRule struct {
	SoDRuleID string `json:"sod_rule_id"`

	DomainCode string `json:"domain_code"`
	ActionA    string `json:"action_a"`
	ActionB    string `json:"action_b"`

	// ConflictType is data only (e.g. "MUTUALLY_EXCLUSIVE").
	ConflictType string `json:"conflict_type"`

	// JurisdictionID is nil for a globally-applicable rule.
	JurisdictionID *string `json:"jurisdiction_id"`

	// TenantID is nil for a rule that applies across every tenant. A
	// non-nil value scopes the rule to one tenant only — mirrors
	// JurisdictionID's own NULL = global convention on this same table.
	TenantID *string `json:"tenant_id"`

	ActiveFlag bool      `json:"active_flag"`
	CreatedAt  time.Time `json:"created_at"`
	Version    int64     `json:"version"`

	RulePublication
}

// ConflictTypeOwnObjectForbidden is the conflict_type convention for a
// dynamic, own-object Separation-of-Duties rule (ZS-IAM-001 §10.2): a
// principal who prepared/owns a resource must not also perform ActionType
// against that same resource (the spec's own example: "a preparer cannot
// approve their own object" — resource.preparer_id == subject_id AND
// action == approve → DENY). Expressed as a self-referential SoDRule row
// (ActionA == ActionB == the guarded action) rather than a new table or
// column: conflict_type is already documented as data only, so a new
// value needs no schema change, and CheckSoDConflict's existing
// held-actions-pair query cannot accidentally match it — that query
// excludes the candidate action from the caller's "other held actions"
// set before searching, so a self-referential row is invisible to it. The
// evaluation path for this convention is CheckOwnObjectSoD, a distinct
// query keyed on the action alone.
const ConflictTypeOwnObjectForbidden = "OWN_OBJECT_FORBIDDEN"

// AccessDecisionLog is the append-only evidence record for every
// authorization evaluation — grant or deny. Critical constraint: "no
// material action executes without an authorization decision artifact."
// Never updated or deleted once written.
type AccessDecisionLog struct {
	AccessDecisionID string `json:"access_decision_id"`

	PrincipalID   string `json:"principal_id"`
	LegalEntityID string `json:"legal_entity_id"`
	ActionType    string `json:"action_type"`

	// DecisionOutcome: GRANTED | DENIED.
	DecisionOutcome string `json:"decision_outcome"`

	// DecisionBasis is a human-readable explanation of which layer produced
	// the outcome (e.g. "rbac:role=FINANCE_APPROVER", "sod:conflict with
	// PAYMENT_INITIATE", "no_grant") — never just "denied" with no reason.
	DecisionBasis string `json:"decision_basis"`

	// TenantID is the tenant the decision was made in scope of. Nullable
	// because /v1/authorize cannot require it without breaking every caller
	// that predates it — see RecordAccessDecisionParams.TenantID.
	TenantID *string `json:"tenant_id,omitempty"`

	CorrelationID string    `json:"correlation_id"`
	DecidedAt     time.Time `json:"decided_at"`

	// ── Decision evidence (000023; GOV-03 Evidence, ZS-IAM-001 §8.2, §20) ──

	// Decision is the §7 stage 9 value: PERMIT | DENY | STEP_UP |
	// REQUIRE_APPROVAL. DecisionOutcome keeps the /v1/authorize vocabulary.
	Decision string `json:"decision,omitempty"`
	// PolicySetVersion is the configuration watermark the decision was made
	// under ("cfg.<authz_config_history id>"), so it can be replayed exactly.
	PolicySetVersion string   `json:"policy_set_version,omitempty"`
	Obligations      []string `json:"obligations"`
	ReasonCodes      []string `json:"reason_codes"`
	// MatchedGrants are the assignment/role references that supplied the grant.
	MatchedGrants    []string   `json:"matched_grants"`
	ResourceType     string     `json:"resource_type,omitempty"`
	ResourceID       string     `json:"resource_id,omitempty"`
	ResourceVersion  string     `json:"resource_version,omitempty"`
	AttributesDigest string     `json:"attributes_digest,omitempty"`
	SessionAssurance string     `json:"session_assurance,omitempty"`
	OnBehalfOf       string     `json:"on_behalf_of,omitempty"`
	DelegationID     string     `json:"delegation_id,omitempty"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	// SessionKind / SessionID (000034, AU-13): the JIT (PRIVILEGED),
	// BREAK_GLASS or SUPPORT session the decision was made in.
	SessionKind string `json:"session_kind,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
}

// ── principal status ─────────────────────────────────────────────────────────

// PrincipalStatusProjection is the read-model of identity-context-svc's
// principal status, evaluated as LAYER 0 of /v1/authorize — before RBAC, and
// therefore before anything else can grant.
//
// DENY-ONLY, and ABSENT MEANS ACTIVE. A principal with no projected row
// evaluates exactly as it did before this layer existed, which is what lets
// the table ship empty (same shape as ABACRule). The layer can only ever
// remove access from a principal identity-context-svc has explicitly said is
// not active; it never confers anything.
//
// The status is per tenant because that is how identity-context-svc publishes
// it. See Store.FindPrincipalStatus for what a tenantless caller resolves,
// which is the case that matters most: most of this endpoint's callers send no
// tenant, and a gate they could escape by omitting a header would not be one.
type PrincipalStatusProjection struct {
	PrincipalID string `json:"principal_id"`
	TenantID    string `json:"tenant_id"`

	// Status is identity-context-svc's PrincipalStatus verbatim. Data only —
	// anything other than PrincipalStatusActive denies, INCLUDING a value this
	// build has never seen, which is the fail-closed direction for a status
	// nobody here can interpret.
	Status string `json:"status"`

	SourceService string `json:"source_service"`

	// StatusChangedAt is when upstream says the change happened, nil when the
	// payload did not carry it.
	StatusChangedAt *time.Time `json:"status_changed_at,omitempty"`
	ProjectedAt     time.Time  `json:"projected_at"`
}

// PrincipalStatusActive is the ONE status that permits evaluation to continue.
// Spelled as the allow-list rather than as a deny-list of SUSPENDED/DISABLED:
// identity-context-svc may add a fourth status, and a deny-list would silently
// admit it.
const PrincipalStatusActive = "ACTIVE"

// Legal entity statuses as tenant-entity-registry-svc publishes them on
// entity.status.changed. SUSPENDED and DISSOLVED are negative controls;
// DORMANT permits with an obligation.
const (
	EntityStatusDormant   = "DORMANT"
	EntityStatusSuspended = "SUSPENDED"
	EntityStatusDissolved = "DISSOLVED"
)

// ProjectEntityStatusParams is the lifecycle consumer's write for
// entity.status.changed: latest event wins, older ones are ignored.
// RepointMergedSubjectParams is identity-context-svc's identity.subject.merged:
// DuplicateID was retired into SurvivorID (ORG-1 MergeDuplicateIdentity).
type RepointMergedSubjectParams struct {
	TenantID      string
	SurvivorID    string
	DuplicateID   string
	Actor         string
	CorrelationID string
}

type ProjectEntityStatusParams struct {
	LegalEntityID   string
	TenantID        string
	Status          string
	StatusChangedAt time.Time
}

// ProjectPrincipalStatusParams is the write shape used by the principal
// lifecycle consumer. An UPSERT on (tenant_id, principal_id) — the broker
// redelivers, and a status is a current value rather than an append-only
// history, so the latest event wins.
type ProjectPrincipalStatusParams struct {
	PrincipalID string
	// TenantID is required: the consumer refuses to project without one
	// rather than write a row no policy can match.
	TenantID        string
	Status          string
	SourceService   string
	StatusChangedAt *time.Time
}

// PrivilegedSessionStatus represents the lifecycle state of a JIT privileged session (ZS-IAM-001 §13 & §21).
const (
	PrivilegedSessionStatusActive  = "ACTIVE"
	PrivilegedSessionStatusRevoked = "REVOKED"
	PrivilegedSessionStatusExpired = "EXPIRED"
)

// PrivilegedSession records a time-bound Just-In-Time elevation grant (ZS-IAM-001 §13 & §21).
// Provides elevated actions for a specific principal, tied to an audit ticket and reason.
type PrivilegedSession struct {
	SessionID        string     `json:"session_id"`
	TenantID         string     `json:"tenant_id"`
	PrincipalID      string     `json:"principal_id"`
	RequestedActions []string   `json:"requested_actions"`
	TicketRef        string     `json:"ticket_ref"`
	Reason           string     `json:"reason"`
	Status           string     `json:"status"`
	DurationSeconds  int        `json:"duration_seconds"`
	ExpiresAt        time.Time  `json:"expires_at"`
	CreatedAt        time.Time  `json:"created_at"`
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
	RevokedBy        *string    `json:"revoked_by,omitempty"`
	// 000030: §13 request fields, approval and post-session review.
	RequestedBy       *string    `json:"requested_by,omitempty"`
	ResourceScope     *string    `json:"resource_scope,omitempty"`
	TargetEnvironment *string    `json:"target_environment,omitempty"`
	HighImpact        bool       `json:"high_impact"`
	ApprovedBy        *string    `json:"approved_by,omitempty"`
	ApprovedAt        *time.Time `json:"approved_at,omitempty"`
	ReviewStatus      string     `json:"review_status"`
	ReviewedBy        *string    `json:"reviewed_by,omitempty"`
	ReviewedAt        *time.Time `json:"reviewed_at,omitempty"`
	ReviewNotes       *string    `json:"review_notes,omitempty"`
	// 000033: the step-up the requester and the approver each proved (A-03).
	RequesterStepUp *StepUpEvidence `json:"requester_step_up,omitempty"`
	ApproverStepUp  *StepUpEvidence `json:"approver_step_up,omitempty"`
	// RecordVersion is the optimistic-concurrency token (migration 000037).
	RecordVersion int64 `json:"record_version"`
}

// CreatePrivilegedSessionParams holds the parameters to issue a new JIT privileged session.
type CreatePrivilegedSessionParams struct {
	TenantID          string
	PrincipalID       string
	RequestedActions  []string
	TicketRef         string
	Reason            string
	DurationSeconds   int
	RequestedBy       string
	ResourceScope     string
	TargetEnvironment string
	// HighImpact sessions start PENDING_APPROVAL and grant nothing until an
	// independent approver approves (§13).
	HighImpact bool
	// MaxDurationSeconds is the configured maximum (B-01); a longer request is
	// ErrSessionDurationExceeded. Zero applies the built-in 24 h ceiling.
	MaxDurationSeconds int
	// StepUp is the requester's proven authentication (A-03), recorded.
	StepUp *StepUpEvidence
}

// BreakGlassSessionStatus represents the lifecycle state of an emergency break-glass session (ZS-IAM-001 §14 & §21).
const (
	// PENDING_APPROVAL / REJECTED (000034, AU-02): a request waits for its
	// independent approvers and grants nothing until the quorum is met.
	BreakGlassSessionStatusPendingApproval = "PENDING_APPROVAL"
	BreakGlassSessionStatusRejected        = "REJECTED"
	BreakGlassSessionStatusActive          = "ACTIVE"
	BreakGlassSessionStatusRevoked         = "REVOKED"
	BreakGlassSessionStatusExpired         = "EXPIRED"
)

// BreakGlassSession records an emergency time-bound access grant tied to a declared incident (ZS-IAM-001 §14 & §21).
type BreakGlassSession struct {
	SessionID        string     `json:"session_id"`
	TenantID         string     `json:"tenant_id"`
	PrincipalID      string     `json:"principal_id"`
	IncidentID       string     `json:"incident_id"`
	Reason           string     `json:"reason"`
	RequestedActions []string   `json:"requested_actions"`
	Status           string     `json:"status"`
	DurationSeconds  int        `json:"duration_seconds"`
	ExpiresAt        time.Time  `json:"expires_at"`
	CreatedAt        time.Time  `json:"created_at"`
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
	RevokedBy        *string    `json:"revoked_by,omitempty"`
	// 000030: requester and the mandatory post-event review (§14).
	RequestedBy  *string    `json:"requested_by,omitempty"`
	ReviewStatus string     `json:"review_status"`
	ReviewedBy   *string    `json:"reviewed_by,omitempty"`
	ReviewedAt   *time.Time `json:"reviewed_at,omitempty"`
	ReviewNotes  *string    `json:"review_notes,omitempty"`
	// 000033: the step-up the requester proved (A-03, §14).
	RequesterStepUp *StepUpEvidence `json:"requester_step_up,omitempty"`
	// 000034 (AU-02): the approval the session waits for, and who gave it.
	ApprovalsRequired int                  `json:"approvals_required"`
	Approvals         []BreakGlassApproval `json:"approvals"`
	ApprovedBy        *string              `json:"approved_by,omitempty"`
	ApprovedAt        *time.Time           `json:"approved_at,omitempty"`
	RejectedBy        *string              `json:"rejected_by,omitempty"`
	RejectedAt        *time.Time           `json:"rejected_at,omitempty"`
	RequestExpiresAt  *time.Time           `json:"request_expires_at,omitempty"`
	// RecordVersion is the optimistic-concurrency token (migration 000037).
	RecordVersion int64 `json:"record_version"`
}

// BreakGlassApproval is one independent approver's approval of a break-glass
// request, with the step-up they proved (GOV-12 CheckerApprovalRecorded).
type BreakGlassApproval struct {
	ApproverID string          `json:"approver_id"`
	ApprovedAt time.Time       `json:"approved_at"`
	StepUp     *StepUpEvidence `json:"step_up,omitempty"`
}

type CreateBreakGlassSessionParams struct {
	TenantID         string
	PrincipalID      string
	IncidentID       string
	Reason           string
	RequestedActions []string
	DurationSeconds  int
	RequestedBy      string
	// MaxDurationSeconds: see CreatePrivilegedSessionParams. Zero applies 2 h.
	MaxDurationSeconds int
	StepUp             *StepUpEvidence
	// ApprovalsRequired is the quorum (AUTHZ_BREAK_GLASS_APPROVALS); below 1
	// is read as 1 — break-glass is never self-activating.
	ApprovalsRequired int
}

// SupportSessionStatus represents the lifecycle state of a tenant support session (ZS-IAM-001 §15 & §21).
const (
	SupportSessionStatusActive  = "ACTIVE"
	SupportSessionStatusRevoked = "REVOKED"
	SupportSessionStatusExpired = "EXPIRED"
)

// SupportSession records a purpose-bound tenant support / diagnostic access session (ZS-IAM-001 §15 & §21).
type SupportSession struct {
	SessionID             string     `json:"session_id"`
	TenantID              string     `json:"tenant_id"`
	SupportOperatorID     string     `json:"support_operator_id"`
	TicketRef             string     `json:"ticket_ref"`
	Purpose               string     `json:"purpose"`
	ReadOnly              bool       `json:"read_only"`
	AllowBulkExport       bool       `json:"allow_bulk_export"`
	AllowedActions        []string   `json:"allowed_actions"`
	Status                string     `json:"status"`
	DurationSeconds       int        `json:"duration_seconds"`
	ExpiresAt             time.Time  `json:"expires_at"`
	TenantConsentObtained bool       `json:"tenant_consent_obtained"`
	CreatedAt             time.Time  `json:"created_at"`
	RevokedAt             *time.Time `json:"revoked_at,omitempty"`
	RevokedBy             *string    `json:"revoked_by,omitempty"`
	RequestedBy           *string    `json:"requested_by,omitempty"`
	// RecordVersion is the optimistic-concurrency token (migration 000037).
	RecordVersion int64 `json:"record_version"`
	// SupportContextID is the identity-context-svc support grant this session
	// was made from (000049); empty for a session made here directly.
	SupportContextID string `json:"support_context_id,omitempty"`
	// SubjectPrincipalID limits the session to one person's records; empty
	// means tenant-wide (000049).
	SubjectPrincipalID string `json:"subject_principal_id,omitempty"`
}

// GrantSupportSessionParams makes a support session from an approved
// identity support grant (identity.support_context.attached, 11 Dec 2026).
// The session is read-only, consented (the tenant's own approver approved the
// grant), export off, and ends when the grant does.
type GrantSupportSessionParams struct {
	TenantID           string
	SupportContextID   string
	SupportOperatorID  string
	SubjectPrincipalID string
	TicketRef          string
	Purpose            string
	AllowedActions     []string
	RequestedBy        string
	ExpiresAt          time.Time
}

type CreateSupportSessionParams struct {
	TenantID              string
	SupportOperatorID     string
	TicketRef             string
	Purpose               string
	ReadOnly              bool
	AllowBulkExport       bool
	AllowedActions        []string
	DurationSeconds       int
	TenantConsentObtained bool
	RequestedBy           string
	// MaxDurationSeconds: see CreatePrivilegedSessionParams. Zero applies 24 h.
	MaxDurationSeconds int
}

// ── params ───────────────────────────────────────────────────────────────────

type CreateRoleParams struct {
	RoleID               string
	TenantID             string
	RoleCode             string
	RoleName             string
	RoleScopeType        string
	CreatedByPrincipalID string
}

type CreatePermissionBundleParams struct {
	PermissionBundleID string
	RoleID             string
	BundleCode         string
	PermittedActions   []string
	// ExpectedVersion, when non-zero, makes a replace conditional on the
	// existing bundle still being at that version (ErrVersionConflict if not).
	ExpectedVersion int64
}

type CreateRoleAssignmentParams struct {
	PrincipalRoleAssignmentID string
	PrincipalID               string
	RoleID                    string
	// LegalEntityID is nil for a tenant-wide assignment — only accepted
	// when the target role's RoleScopeType is "TENANT"; see
	// Store.CreateRoleAssignment.
	LegalEntityID *string
	BookID        *string
	OrgUnitID     *string
	EffectiveFrom time.Time
	// EffectiveTo is optional: nil is open-ended. When set it must be after
	// EffectiveFrom (Authorization Standard §9: an assignment carries
	// "effective dates", and §22 the same of access_assignment).
	EffectiveTo *time.Time

	// ApprovalStatus is APPROVED or PENDING_APPROVAL ("" = APPROVED).
	// ApprovedBy is the independent approver of an APPROVED privileged
	// grant; ApprovalExpiresAt bounds a PENDING one.
	ApprovalStatus    string
	ApprovedBy        *string
	ApprovalReference *string
	ApprovalExpiresAt *time.Time
	AssignedBy        string
}

type CreateDelegatedAuthorityParams struct {
	DelegatedAuthorityID string
	// TenantID is the caller's VERIFIED tenant scope, from X-Tenant-Id.
	// Required — the store refuses rather than writing a row no policy can
	// match, behind the handler's own requireTenant.
	TenantID             string
	DelegatorPrincipalID string
	DelegatePrincipalID  string
	ScopeType            string
	// LegalEntityID is nil for a tenant-wide delegation.
	LegalEntityID       *string
	BookID              *string
	OrgUnitID           *string
	AuthorityLimitType  *string
	AuthorityLimitValue *string
	// DelegatedActions is the subset conferred. Nil means the delegator's
	// full authority — see DelegatedAuthority.DelegatedActions.
	DelegatedActions []string
	EffectiveFrom    time.Time
	EffectiveTo      *time.Time

	// Reason and ApprovalReference (ZS-IAM-001 §11; 000025).
	Reason            *string
	ApprovalReference *string

	// SourceService / SourceDelegationID identify the upstream record when
	// this row is projected from delegated-authority-svc's events rather
	// than authored here. Both empty for a locally-authored delegation.
	SourceService      string
	SourceDelegationID string
}

// ProjectDelegationParams is the write shape used by the authority.* event
// consumer. Distinct from CreateDelegatedAuthorityParams because a projection
// is an UPSERT keyed on the UPSTREAM id — the broker redelivers, and a
// consumer that inserted on every delivery would multiply one delegation into
// several rows that /v1/authorize would then union.
type ProjectDelegationParams struct {
	SourceService        string
	SourceDelegationID   string
	TenantID             string
	DelegatorPrincipalID string
	DelegatePrincipalID  string
	// LegalEntityID is nil for a tenant-wide delegation.
	LegalEntityID *string
	BookID        *string
	OrgUnitID     *string
	// DelegatedActions is the action set the upstream event named. Upstream
	// delegates ONE action per grant, so this normally holds exactly one —
	// which is precisely the subset case that had no representation in this
	// table before 000008.
	DelegatedActions []string
	EffectiveFrom    time.Time
	EffectiveTo      *time.Time
	// SourceVersion is the upstream grant's version; one older than the
	// projection holds is ignored (a replayed event must not undo a later one).
	SourceVersion int64
	// The delegation's own ceiling, in minor units, as the upstream grant set
	// it. Nil means the delegation sets no ceiling of that kind.
	LimitMinor    *int64
	LimitCurrency *string
	LimitQuantity *int64
}

// DelegationCeiling is the ceiling one active delegation places on the
// authority it confers (delegated-authority-svc authority_limit_*).
type DelegationCeiling struct {
	SourceDelegationID string
	// DelegatorPrincipalID is whose authority the delegation transmits. The
	// delegation can confer no more than that principal's own limits allow.
	DelegatorPrincipalID string
	LimitMinor           *int64
	LimitCurrency        *string
	LimitQuantity        *int64
}

type CreateSoDRuleParams struct {
	SoDRuleID      string
	DomainCode     string
	ActionA        string
	ActionB        string
	ConflictType   string
	JurisdictionID *string
	TenantID       *string
	// RequestedBy / Reason: the maker of the publication request (000036).
	RequestedBy string
	Reason      string
}

// EvaluateParams holds input for the core authorization evaluation.
type EvaluateParams struct {
	PrincipalID   string
	LegalEntityID string
	ActionType    string
	CorrelationID string
	// TenantID is optional — omit it to preserve today's behavior (only
	// globally-applicable SoD rules are considered). Callers that supply
	// it also get tenant-scoped SoD rules evaluated.
	TenantID string
}

// ── errors ───────────────────────────────────────────────────────────────────

// RecordAccessDecisionParams is the write shape for access_decision_log.
// A struct rather than seven positional strings, because tenant_id was the
// seventh and adding it positionally is exactly how a caller ends up passing
// the correlation ID as the tenant.
type RecordAccessDecisionParams struct {
	PrincipalID   string
	LegalEntityID string
	ActionType    string
	Outcome       string

	// SkipLedgerRelay: record the decision in access_decision_log as always,
	// but do not queue it for the governance ledger. Set only for a probe —
	// one of several alternatives a verified caller tries in turn, whose DENY
	// is not a refusal of the caller's action (see authorizeRequest.Probe).
	SkipLedgerRelay bool

	// Evidence (000023). All optional: the admin-gate checks record only the
	// core fields. PolicySetVersion is not here — the store reads it in the
	// insert's own transaction, so it is the version actually in force.
	Decision         string
	Obligations      []string
	ReasonCodes      []string
	MatchedGrants    []string
	ResourceType     string
	ResourceID       string
	ResourceVersion  string
	AttributesDigest string
	SessionAssurance string
	OnBehalfOf       string
	DelegationID     string
	ExpiresAt        *time.Time
	Basis            string
	CorrelationID    string
	SessionKind      string
	SessionID        string

	// TenantID is the caller's verified tenant scope, empty when the caller
	// supplied none. Stored as SQL NULL when empty: /v1/authorize is called
	// by ~60 services and most do not send a tenant yet, so requiring one
	// would deny every one of those callers rather than record an
	// unattributed decision. A NULL-tenant row is deliberately NOT readable
	// through GET /v1/access-decisions/{id}, which is tenant-scoped.
	TenantID string

	// Events, when set, builds the events this decision publishes from the
	// recorded row. The store writes them to outbox_events in the SAME
	// transaction as the decision, so a recorded decision always has its
	// events — a Kafka outage delays them instead of losing them. Nil writes
	// none (internal admin-gate checks publish nothing).
	Events func(AccessDecisionLog) ([]OutboxMessage, error)
}

// GrantingAssignment is one assignment that confers an action: the §20
// "assignment references" a decision records.
type GrantingAssignment struct {
	AssignmentID string
	RoleID       string
	RoleCode     string
}

// OutboxMessage is one event waiting in outbox_events: the Kafka key and the
// fully built envelope, so the relay publishes exactly what was committed.
type OutboxMessage struct {
	EventType string
	Key       string
	Value     []byte
	TenantID  string
}

// ListAccessDecisionsParams filters the decision log for
// GET /v1/access-decisions.
//
// WHY THIS EXISTS. Doc 03 §8.3 sets two evidence obligations on this service:
// "every decision logged with actor, action, basis, and outcome", and "denials
// must be evidentially retrievable". The first held from 000001. The second did
// not, because the only read was FindAccessDecisionByID — retrieval by primary
// key, which is retrieval only for somebody who already holds the key. A
// denial's id exists in one place: the response handed to the service that was
// refused. Auditing a denial therefore meant reading the CALLING service's logs
// to find a UUID to give back to this one, which is not what "evidentially
// retrievable" describes.
//
// Every field is optional; each one narrows. TenantID is NOT here — it comes
// from the caller's verified scope, never from a filter, so a filter can never
// widen the read past the tenant. See Store.ListAccessDecisions.
type ListAccessDecisionsParams struct {
	// PrincipalID narrows to one actor: "what has this principal been
	// refused". Served by 000009's (principal_id, decided_at DESC) index.
	PrincipalID string

	// Outcome narrows to GRANTED or DENIED. The reason 000012 exists: DENIED
	// is a small minority of a very large table, and it is the half the
	// evidence obligation names.
	Outcome string

	// ActionType and LegalEntityID narrow further. Neither is a leading
	// predicate — both are applied after tenant and date have already reduced
	// the scan — which is why 000012 deliberately indexes neither.
	ActionType    string
	LegalEntityID string

	// DecidedFrom / DecidedTo bound the window, inclusive-exclusive. Nil means
	// unbounded on that side. access_decision_log is partitioned by
	// decided_at, so a bounded window is also partition pruning.
	DecidedFrom *time.Time
	DecidedTo   *time.Time

	// SessionID narrows to the decisions made in one JIT, break-glass or
	// support session (AU-13): "the commands executed under it".
	SessionID string

	// Limit is capped by the store — see MaxAccessDecisionPageSize.
	Limit int

	// Cursor continues a previous page. Empty starts at the newest decision.
	Cursor AccessDecisionCursor
}

// AccessDecisionCursor is a keyset position in the decision log, ordered
// newest-first by (decided_at, access_decision_id).
//
// KEYSET, NOT OFFSET, and on this table that is not a preference. OFFSET makes
// the database walk and discard every skipped row, so page 200 of an audit
// costs 200 pages of work — on the largest table on the platform, across every
// monthly partition. Worse, the log is append-only and constantly appended to,
// so a row inserted during paging shifts every subsequent offset and an
// auditor silently never sees one decision while seeing another twice.
//
// A keyset position is stable against concurrent inserts: new rows are newer
// than the cursor and sort ahead of it, so they appear on a re-read of page one
// and never displace what a later page returns.
//
// access_decision_id is the tie-breaker because decided_at is not unique —
// /v1/authorize is called concurrently by 111 services and two decisions can
// share a timestamp. Ordering on the timestamp alone would let a page boundary
// fall between two rows with equal timestamps and drop or repeat one.
type AccessDecisionCursor struct {
	DecidedAt        time.Time
	AccessDecisionID string
}

// IsZero reports whether this cursor names no position, i.e. start from the
// newest decision.
func (c AccessDecisionCursor) IsZero() bool {
	return c.AccessDecisionID == "" || c.DecidedAt.IsZero()
}

// Encode renders the cursor as one opaque token for the wire.
//
// Opaque on purpose: it is a position, not an offset an API consumer should be
// composing by hand. The encoding is base64 of "RFC3339Nano|uuid", which is
// legible in a log when somebody has to debug a page boundary, without being a
// shape callers will start constructing.
func (c AccessDecisionCursor) Encode() string {
	if c.IsZero() {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(
		[]byte(c.DecidedAt.UTC().Format(time.RFC3339Nano) + "|" + c.AccessDecisionID))
}

// DecodeAccessDecisionCursor parses a token produced by
// AccessDecisionCursor.Encode.
//
// A malformed token is an error rather than a silent reset to page one:
// starting over when the caller asked to continue would hand an auditor the
// newest page while they believed they were reading the oldest, which is the
// kind of wrong that is not visible in the output.
func DecodeAccessDecisionCursor(token string) (AccessDecisionCursor, error) {
	if token == "" {
		return AccessDecisionCursor{}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return AccessDecisionCursor{}, ErrInvalidCursor
	}
	at, id, found := strings.Cut(string(raw), "|")
	if !found || at == "" || id == "" {
		return AccessDecisionCursor{}, ErrInvalidCursor
	}
	decidedAt, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return AccessDecisionCursor{}, ErrInvalidCursor
	}
	return AccessDecisionCursor{DecidedAt: decidedAt, AccessDecisionID: id}, nil
}

// AccessDecisionPage is one page of the decision log plus where to continue.
type AccessDecisionPage struct {
	Decisions []AccessDecisionLog `json:"decisions"`

	// NextCursor is empty when this is the last page. Its presence is the
	// only correct test for "there is more" — a full page is not proof, and a
	// short page is not proof of the end either once a filter is applied.
	NextCursor string `json:"next_cursor,omitempty"`
}

// The page-size bounds for ListAccessDecisions.
//
// MaxAccessDecisionPageSize is a CAP, not a suggestion: this is an
// unauthenticated-by-action read of the platform's audit trail, and an
// unbounded limit is how one console request scans a month of every service's
// decisions. A caller wanting more pages, not a bigger page, is the intended
// shape.
const (
	DefaultAccessDecisionPageSize = 50
	MaxAccessDecisionPageSize     = 200
)

// ErrInvalidCursor means the continuation token was not one this service
// issued. Refused rather than ignored — see DecodeAccessDecisionCursor.
var ErrInvalidCursor = errorString("invalid pagination cursor")

// ErrInvalidDecisionOutcomeFilter means the outcome filter named neither
// GRANTED nor DENIED. Refused rather than matching nothing, because a listing
// that is empty because of a typo looks exactly like a tenant with no
// decisions — and on an audit read those two must not be confusable.
var ErrInvalidDecisionOutcomeFilter = errorString("decision_outcome filter must be GRANTED or DENIED")

// ErrPrincipalStatusIncomplete means a status projection arrived without the
// principal or the status it is about. Refused rather than written: a row with
// an empty status would be read as not-ACTIVE by the gate and would deny that
// principal everything, from a malformed event.
var ErrPrincipalStatusIncomplete = errorString("principal status projection requires principal_id and status")

// ErrPrincipalStatusStale means a newer status for that principal is already
// stored, so the event was not applied. NOT an error condition for the
// consumer — see Store.ProjectPrincipalStatus. It exists so "did not apply
// because it was old" is distinguishable from "did not apply because the write
// failed", which are the same return value otherwise.
var ErrPrincipalStatusStale = errorString("a newer principal status is already projected")

var ErrRoleNotFound = errorString("role not found")

// ErrVersionConflict: an update carried an expected_version the object is no
// longer at — somebody else changed it since the caller read it.
var ErrVersionConflict = errorString("the object has changed since the expected version")
var ErrRoleAssignmentNotFound = errorString("role assignment not found")
var ErrLegalEntityRequiredForRoleScope = errorString("legal_entity_id is required: this role's scope_type is not TENANT")
var ErrDelegatedAuthorityNotFound = errorString("delegated authority not found")

// ErrStaleProjection: a delegation event older than the projection it would
// change. Ignored, never applied.
var ErrStaleProjection = errorString("delegation event is older than the projection")

// ErrTenantScopeRequired means a delegation operation was attempted without a
// verified tenant. Since 000006 delegated_authorities.tenant_id is NOT NULL and
// every read carries a tenant predicate, so a tenantless call could only either
// write a row no policy can match or read across tenants. Refusing is the only
// correct outcome — this is a defence-in-depth guard behind the handler's own
// requireTenant, not the primary check.
var ErrTenantScopeRequired = errorString("delegation operations require a verified tenant scope")
var ErrAccessDecisionNotFound = errorString("access decision not found")

// ErrProjectionSourceRequired means a projection write arrived without the
// upstream (service, id) pair it is keyed on. Such a row could not be
// deduplicated on redelivery or revoked by a later event, so it is refused
// rather than written — see Store.ProjectDelegation.
var ErrProjectionSourceRequired = errorString("projected delegation requires source_service and source_delegation_id")

// ErrSoDRuleNotFound means no sod_rules row with that id exists in the
// caller's tenant scope. A PLATFORM-WIDE rule (tenant_id NULL) reads as absent
// from any one tenant's scope on purpose — see Store.SetSoDRuleActive.
var ErrSoDRuleNotFound = errorString("sod rule not found")

// ErrABACRuleNotFound means no abac_rules row with that id exists in the
// caller's tenant scope.
var ErrABACRuleNotFound = errorString("abac rule not found")

// ErrPermissionBundleNotFound means no permission_bundles row with that id is
// reachable from the caller's tenant scope. permission_bundles carries no
// tenant_id of its own, so "reachable" means its role_id resolves to a role
// in that tenant — the same route 000007's policy takes.
var ErrPermissionBundleNotFound = errorString("permission bundle not found")

// ErrUnsupportedABACOperator means the rule named an operator the evaluator
// does not implement. Refused at creation (400) rather than discovered when a
// request is denied by a rule nobody can evaluate — see ABACOperators.
var ErrUnsupportedABACOperator = errorString("unsupported abac operator")

// ErrABACOperandRequired means a comparison operator was given no operand to
// compare against. Under REQUIRE such a rule denies every request for the
// action; under FORBID it permits every one. Both are silent, so the rule is
// refused rather than stored.
var ErrABACOperandRequired = errorString("this abac operator requires attribute_value")

// ErrUnsupportedABACEffect means the rule named neither REQUIRE nor FORBID.
// There is no third, safe interpretation of an unknown effect on a deny-only
// layer, so it is refused at creation.
var ErrUnsupportedABACEffect = errorString("unsupported abac effect: expected REQUIRE or FORBID")
var ErrPrivilegedSessionNotFound = errorString("privileged session not found")
var ErrPrivilegedSessionExpired = errorString("privileged session has expired")
var ErrPrivilegedSessionInactive = errorString("privileged session is not active")
var ErrPrivilegedSessionIncomplete = errorString("privileged session requires principal_id, ticket_ref, and reason")
var ErrBreakGlassSessionNotFound = errorString("break-glass session not found")
var ErrBreakGlassSessionExpired = errorString("break-glass session has expired")
var ErrBreakGlassSessionInactive = errorString("break-glass session is not active")
var ErrBreakGlassSessionIncomplete = errorString("break-glass session requires principal_id, incident_id, and reason")
var ErrBreakGlassIncidentRequired = errorString("break-glass session requires a declared incident_id (Scenario A16)")
var ErrSupportSessionNotFound = errorString("support session not found")
var ErrSupportSessionExpired = errorString("support session has expired")
var ErrSupportSessionInactive = errorString("support session is not active")
var ErrSupportSessionIncomplete = errorString("support session requires support_operator_id, ticket_ref, and purpose")
var ErrSupportBulkExportForbidden = errorString("bulk export forbidden in support session (Scenario A14)")
var ErrSupportReadOnlyViolation = errorString("write operations forbidden in read-only support session")
var ErrInvalidTransition = errorString("invalid revocation status transition")
var ErrConflict = errorString("conflict: record already exists with differing attributes")
var ErrStoreUnavailable = errorString("authorization store unavailable")
var ErrJurisdictionNotFound = errorString("jurisdiction not found")
var ErrJurisdictionServiceUnavailable = errorString("jurisdiction-rules-svc unavailable")
var ErrAuthorityLimitNotFound = errorString("authority limit not found")
var ErrAuthorityLimitTargetRequired = errorString("authority limit requires at least one of principal_id or role_id")
var ErrWorkloadBindingNotFound = errorString("workload binding not found")

// AuthorityLimit defines the foundational approval and signing limit for a principal
// or role within an optional legal entity, book, or org-unit scope (ZS-IAM-001 §12, §21, §22).
type AuthorityLimit struct {
	AuthorityLimitID string  `json:"authority_limit_id"`
	TenantID         string  `json:"tenant_id"`
	PrincipalID      *string `json:"principal_id,omitempty"`
	RoleID           *string `json:"role_id,omitempty"`
	AuthorityType    string  `json:"authority_type"`
	LegalEntityID    *string `json:"legal_entity_id,omitempty"`
	BookID           *string `json:"book_id,omitempty"`
	OrgUnitID        *string `json:"org_unit_id,omitempty"`
	// LimitKind is MONETARY (an amount in Currency) or QUANTITY (a whole
	// count, no currency) — 000040, decision S8-D1.
	LimitKind     string     `json:"limit_kind"`
	Currency      string     `json:"currency,omitempty"`
	LowerLimit    string     `json:"lower_limit"`
	UpperLimit    string     `json:"upper_limit"`
	EffectiveFrom time.Time  `json:"effective_from"`
	EffectiveTo   *time.Time `json:"effective_to,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`

	// Governance (000035, AU-03). Only an ACTIVE limit limits anything.
	Status        string     `json:"status"`
	PendingAction *string    `json:"pending_action,omitempty"`
	SupersedesID  *string    `json:"supersedes_id,omitempty"`
	RequestedBy   *string    `json:"requested_by,omitempty"`
	RequestedAt   *time.Time `json:"requested_at,omitempty"`
	RequestReason *string    `json:"request_reason,omitempty"`
	DecidedBy     *string    `json:"decided_by,omitempty"`
	DecidedAt     *time.Time `json:"decided_at,omitempty"`
	LastDecision  *string    `json:"last_decision,omitempty"`
	Version       int64      `json:"version"`
}

type CreateAuthorityLimitParams struct {
	AuthorityLimitID string
	TenantID         string
	PrincipalID      *string
	RoleID           *string
	AuthorityType    string
	LegalEntityID    *string
	BookID           *string
	OrgUnitID        *string
	LimitKind        string // empty means MONETARY
	Currency         string
	LowerLimit       string
	UpperLimit       string
	EffectiveFrom    time.Time
	EffectiveTo      *time.Time

	// RequestedBy / RequestReason: the maker (000035). A limit created through
	// the admin API is PENDING_APPROVAL; Status empty means that.
	RequestedBy   string
	RequestReason string
	// SupersedesID names the ACTIVE limit a change replaces once approved.
	SupersedesID string
}

// ── Canonical Authorization API Contract & Dynamic SoD (ZS-IAM-001 §7, §8, §10.2, §21) ──

const (
	OutcomeGranted = "GRANTED"
	OutcomeDenied  = "DENIED"
	OutcomeStepUp  = "STEP_UP"

	// CanonicalDecisionAllow is kept only so older code compiles; the §8.2
	// decision vocabulary is PERMIT and nothing emits ALLOW any more.
	CanonicalDecisionAllow           = "ALLOW"
	CanonicalDecisionPermit          = "PERMIT"
	CanonicalDecisionDeny            = "DENY"
	CanonicalDecisionStepUp          = "STEP_UP"
	CanonicalDecisionRequireApproval = "REQUIRE_APPROVAL"

	DefaultPolicySetVersion = "2026.08.24.4"
)

// EnvironmentContext captures contextual environment attributes including authentication age,
// assurance level, operational risk, and audience (ZS-IAM-001 §8.1, §16).
type EnvironmentContext struct {
	AuthnAgeSeconds int `json:"authn_age_seconds,omitempty"`
	// AuthnAgeKnown says whether the caller stated an authentication age at
	// all. AuthnAgeSeconds 0 with AuthnAgeKnown false is "not said", which a
	// step-up action treats as not recent (Governance audit N-07) — it used to
	// read as a login zero seconds old.
	AuthnAgeKnown bool   `json:"-"`
	Assurance     string `json:"assurance,omitempty"`
	Risk          string `json:"risk,omitempty"`
	Audience      string `json:"audience,omitempty"`
}

// UnmarshalJSON records whether authn_age_seconds was present.
func (e *EnvironmentContext) UnmarshalJSON(b []byte) error {
	type plain EnvironmentContext
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err == nil {
		_, p.AuthnAgeKnown = keys["authn_age_seconds"]
	}
	*e = EnvironmentContext(p)
	return nil
}

// StepUpRequirement details the required assurance and authentication freshness needed
// when an operation returns STEP_UP (ZS-IAM-001 §7 Stage 7, §8.2, Scenario A26).
type StepUpRequirement struct {
	RequiredAssurance  string `json:"required_assurance"`
	MaxAuthnAgeSeconds int    `json:"max_authn_age_seconds"`
	Reason             string `json:"reason"`
}

// CanonicalDecisionRequest matches ZS-IAM-001 §8.1 for POST /internal/authorization/decisions.
type CanonicalDecisionRequest struct {
	SubjectID           string             `json:"subject_id"`
	PrincipalType       string             `json:"principal_type,omitempty"`
	SessionID           string             `json:"session_id,omitempty"`
	TenantID            string             `json:"tenant_id,omitempty"`
	LegalEntityID       string             `json:"legal_entity_id,omitempty"`
	BookID              string             `json:"book_id,omitempty"`
	OrgUnitID           string             `json:"org_unit_id,omitempty"`
	ResourceType        string             `json:"resource_type,omitempty"`
	ResourceID          string             `json:"resource_id,omitempty"`
	Action              string             `json:"action"`
	ResourceVersion     int                `json:"resource_version,omitempty"`
	ResourceAttributes  map[string]string  `json:"resource_attributes,omitempty"`
	Environment         EnvironmentContext `json:"environment,omitempty"`
	DelegationID        *string            `json:"delegation_id,omitempty"`
	CorrelationID       string             `json:"correlation_id,omitempty"`
	InitiatingSubjectID string             `json:"initiating_subject_id,omitempty"`
	// The emergency and support session layers, as on /v1/authorize. The
	// canonical API accepted only a JIT session_id (Governance audit N-16).
	BreakGlassSessionID string `json:"break_glass_session_id,omitempty"`
	SupportSessionID    string `json:"support_session_id,omitempty"`
}

// CanonicalDecisionResponse matches ZS-IAM-001 §8.2 for POST /internal/authorization/decisions.
type CanonicalDecisionResponse struct {
	Decision             string                 `json:"decision"`
	DecisionID           string                 `json:"decision_id"`
	PolicySetVersion     string                 `json:"policy_set_version"`
	MatchedGrants        []string               `json:"matched_grants"`
	NegativeControls     []string               `json:"negative_controls"`
	Obligations          []string               `json:"obligations"`
	ExpiresAt            string                 `json:"expires_at,omitempty"`
	ReasonCodes          []string               `json:"reason_codes"`
	AvailableActions     []string               `json:"available_actions,omitempty"`
	StepUp               *StepUpRequirement     `json:"step_up,omitempty"`
	AuthorizationContext map[string]interface{} `json:"authorization_context,omitempty"`
	Reason               string                 `json:"reason,omitempty"`
	Basis                string                 `json:"basis,omitempty"`
}

// DeniedActionInfo explains why a particular candidate action is not available.
type DeniedActionInfo struct {
	Action     string `json:"action"`
	ReasonCode string `json:"reason_code"`
	Basis      string `json:"basis"`
}

// StepUpActionInfo describes an action that is available contingent on step-up authentication.
type StepUpActionInfo struct {
	Action             string `json:"action"`
	RequiredAssurance  string `json:"required_assurance"`
	MaxAuthnAgeSeconds int    `json:"max_authn_age_seconds"`
	Reason             string `json:"reason"`
}

// AvailableActionsResponse matches ZS-IAM-001 §21 GET /v1/{resource}/{id}/available-actions.
type AvailableActionsResponse struct {
	ResourceType     string             `json:"resource_type"`
	ResourceID       string             `json:"resource_id"`
	PrincipalID      string             `json:"principal_id"`
	AvailableActions []string           `json:"available_actions"`
	DeniedActions    []DeniedActionInfo `json:"denied_actions,omitempty"`
	StepUpActions    []StepUpActionInfo `json:"step_up_actions,omitempty"`
}

// CapabilitiesResponse matches ZS-IAM-001 §21 GET /v1/me/capabilities.
type CapabilitiesResponse struct {
	PrincipalID   string          `json:"principal_id"`
	TenantID      string          `json:"tenant_id"`
	LegalEntityID string          `json:"legal_entity_id,omitempty"`
	BookID        string          `json:"book_id,omitempty"`
	OrgUnitID     string          `json:"org_unit_id,omitempty"`
	Permissions   []string        `json:"permissions"`
	Modules       []string        `json:"modules"`
	Features      map[string]bool `json:"features"`
}

// WorkloadBinding matches ZS-IAM-001 §16 workload_bindings table.
type WorkloadBinding struct {
	WorkloadID      string    `json:"workload_id"`
	TenantID        string    `json:"tenant_id"`
	AllowedAudience string    `json:"allowed_audience"`
	AllowedActions  []string  `json:"allowed_actions"`
	ActiveFlag      bool      `json:"active_flag"`
	CreatedAt       time.Time `json:"created_at"`
	Version         int64     `json:"version"`
}

type errorString string

func (e errorString) Error() string { return string(e) }
