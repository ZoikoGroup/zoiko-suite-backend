package domain

import "time"

// BR-04a: rule sets, their versions, the pin a run holds, and the input of an
// engine-made match. Errors first: each is a distinct refusal with its own
// HTTP status in the handler.

var (
	ErrMatchingRuleSetExists        = errorString("a matching rule set with this name already exists in the legal entity; publish a new version instead")
	ErrMatchingRuleSetNotFound      = errorString("matching rule set not found")
	ErrMatchingRuleVersionNotFound  = errorString("matching rule version not found")
	ErrMatchingRuleVersionConflict  = errorString("the rule set has a newer version than the one this change is based on")
	ErrMatchingRuleVersionApproved  = errorString("the rule version is already approved and immutable")
	ErrMatchingRuleSelfApproval     = errorString("the creator of a rule version cannot approve it")
	ErrMatchingRuleBackdated        = errorString("effective_from is before the effective date of a version already approved or in effect")
	ErrNoEffectiveMatchingRules     = errorString("the rule set has no approved version in effect today; publish and approve one")
	ErrMatchingRulesIntegrity       = errorString("the stored matching rules do not match their sealed digest")
	ErrMatchingRulesEntityMismatch  = errorString("the rule set belongs to a different legal entity than the run")
	ErrRunMatchingRulesPinned       = errorString("the run already has a different matching rule set pinned")
	ErrRunNotPinnable               = errorString("matching rules can only be pinned to a DRAFT run, before its population is frozen")
	ErrRuleResolutionChanged        = errorString("the rule version in effect changed while pinning; retry")
	ErrRunMatchingRulesNotPinned    = errorString("the run has no matching rules pinned")
	ErrMatchingPinInvalid           = errorString("the matching pin is inconsistent with the rule version or the tolerance")
	ErrToleranceUnavailable         = errorString("the governed tolerance could not be resolved: financial-control-svc is unavailable")
	ErrToleranceNotConfigured       = errorString("no approved, effective tolerance policy exists for this legal entity and metric")
	ErrToleranceContextNotPermitted = errorString("the tolerance policy in effect does not permit the matching context")
	ErrToleranceIntegrity           = errorString("the resolved tolerance failed its integrity check")
	ErrToleranceUnsupportedBasis    = errorString("the governed date tolerance uses a BUSINESS basis, and no business-day calendar exists to count against")
	ErrEngineIdentityNotConfigured  = errorString("the matching engine's service identity is not configured")
	ErrEngineMatchInvalid           = errorString("the engine match does not agree with the run's pinned rules or its frozen population")
	ErrEngineMatchRuleMismatch      = errorString("the engine match names a rule version or digest other than the run's pin")
	ErrEngineMatchNotInPopulation   = errorString("a line or counterpart of the engine match is not in the run's frozen population")
	ErrEngineMatchPassAction        = errorString("the pass does not permit the requested outcome")
)

// MatchingRuleSet is a rule set's identity: scoped to one legal entity, never
// edited. Its rules live in versions.
type MatchingRuleSet struct {
	RuleSetID     string    `json:"rule_set_id"`
	TenantID      string    `json:"tenant_id"`
	LegalEntityID string    `json:"legal_entity_id"`
	Name          string    `json:"name"`
	CreatedBy     string    `json:"created_by"`
	CreatedAt     time.Time `json:"created_at"`
	// LatestVersion is the newest version number (draft or approved); a new
	// version must name it as based_on_version.
	LatestVersion int64 `json:"latest_version"`
}

// MatchingRuleVersion is one immutable version of a rule set's rules: a draft
// until a principal other than its creator approves it, then immutable. It
// governs runs pinned from its effective date, until a later approved version
// takes effect.
type MatchingRuleVersion struct {
	RuleVersionID string        `json:"rule_version_id"`
	TenantID      string        `json:"tenant_id"`
	RuleSetID     string        `json:"rule_set_id"`
	LegalEntityID string        `json:"legal_entity_id"`
	Version       int64         `json:"version"`
	Rules         MatchingRules `json:"rules"`
	RulesSHA256   string        `json:"rules_sha256"`
	EffectiveFrom string        `json:"effective_from"`
	Status        string        `json:"status"` // DRAFT or APPROVED
	Reason        string        `json:"reason"`
	CreatedBy     string        `json:"created_by"`
	CreatedAt     time.Time     `json:"created_at"`
	ApprovedBy    *string       `json:"approved_by,omitempty"`
	ApprovedAt    *time.Time    `json:"approved_at,omitempty"`
}

// CreateMatchingRuleSetRequest publishes a rule set with its first version
// (a draft).
type CreateMatchingRuleSetRequest struct {
	LegalEntityID string        `json:"legal_entity_id"`
	Name          string        `json:"name"`
	Rules         MatchingRules `json:"rules"`
	EffectiveFrom string        `json:"effective_from,omitempty"`
	Reason        string        `json:"reason"`
}

// CreateMatchingRuleVersionRequest publishes a new draft version. BasedOnVersion
// is the latest version the caller read: if another was published since, the
// request is refused (optimistic check).
type CreateMatchingRuleVersionRequest struct {
	BasedOnVersion *int64        `json:"based_on_version"`
	Rules          MatchingRules `json:"rules"`
	EffectiveFrom  string        `json:"effective_from,omitempty"`
	Reason         string        `json:"reason"`
}

// BindMatchingRulesRequest pins a rule set's version in effect to a run.
type BindMatchingRulesRequest struct {
	RuleSetID string `json:"rule_set_id"`
}

// RunMatchingPin is the matching configuration a run is governed by, sealed
// when it was pinned: the exact rule version and its digest, the date it was
// resolved for, and (when the rules reference one) the governed tolerance with
// all its provenance, copied so the run is self-contained and auditable
// without asking financial-control-svc what the value used to be. Append-only.
type RunMatchingPin struct {
	RunID          string               `json:"run_id"`
	TenantID       string               `json:"tenant_id"`
	LegalEntityID  string               `json:"legal_entity_id"`
	RuleSetID      string               `json:"rule_set_id"`
	RuleVersionID  string               `json:"rule_version_id"`
	RuleVersion    int64                `json:"rule_version"`
	RulesSHA256    string               `json:"rules_sha256"`
	ResolutionDate string               `json:"resolution_date"`
	PinnedBy       string               `json:"pinned_by"`
	PinnedAt       time.Time            `json:"pinned_at"`
	Tolerance      *PinnedToleranceView `json:"tolerance,omitempty"`
}

// PinnedToleranceView is the pinned tolerance as the API shows it.
type PinnedToleranceView struct {
	PolicyID            string    `json:"policy_id"`
	PolicyVersion       int       `json:"policy_version"`
	Metric              string    `json:"metric"`
	Context             string    `json:"context"`
	DateToleranceDays   int       `json:"date_tolerance_days"`
	DateBasis           string    `json:"date_basis"`
	AbsoluteTolerance   string    `json:"absolute_tolerance"`
	PercentageTolerance string    `json:"percentage_tolerance"`
	Currency            string    `json:"currency"`
	PermittedContexts   []string  `json:"permitted_contexts"`
	EffectiveFrom       string    `json:"effective_from"`
	ResolvedAsOf        string    `json:"resolved_as_of"`
	ApprovedBy          string    `json:"approved_by"`
	ApprovedAt          time.Time `json:"approved_at"`
	PolicyDigest        string    `json:"policy_digest"`
}

// EngineMatch is an already-determined match handed to RecordEngineMatch. It
// carries NO decision logic: the engine (BR-04b) decides that a candidate is a
// match; this only records it, under the run's pin, atomically. The executing
// identity is not a field: it is the service's own configured identity, never
// supplied by a caller. The pass's action (CONFIRM or PROPOSE) is read from the
// pinned rules, not from here.
type EngineMatch struct {
	RuleVersionID string
	RulesSHA256   string
	PassID        string
	Confidence    string
	LineIDs       []string
	Refs          []MatchGroupRef // journals of the run's frozen book population (or, FromWindow, of its candidate window)
	// FromWindow marks a date-tolerance match whose counterpart is a posting of the run's frozen candidate window (BR-04c).
	// Only a DATE_TOLERANCE pass may set it, and a DATE_TOLERANCE pass may only set it.
	FromWindow bool
}
