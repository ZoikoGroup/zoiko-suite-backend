package domain

import "time"

// Doc 03 §8.5: obligations-svc "Owns obligation definitions … obligation-to-
// entity mappings". A definition is the tenant's catalogue entry for a kind of
// obligation (what it is, where it comes from, who answers for it); each
// change makes a new immutable version. A mapping says which legal entities a
// definition binds, and from when. An Obligation is an instance: one due date
// for one entity, optionally raised from a definition and pinned to the
// version it was raised from, so the record shows what the definition said
// at the time.

// ObligationDefinition is a catalogue entry with its current version inlined.
type ObligationDefinition struct {
	ObligationDefinitionID string     `json:"obligation_definition_id"`
	DefinitionCode         string     `json:"definition_code"`
	CurrentVersion         int        `json:"current_version"`
	DefinitionStatus       string     `json:"definition_status"`
	CreatedAt              time.Time  `json:"created_at"`
	CreatedByPrincipalID   string     `json:"created_by_principal_id"`
	UpdatedAt              time.Time  `json:"updated_at"`
	RetiredAt              *time.Time `json:"retired_at,omitempty"`

	Current *ObligationDefinitionVersion `json:"current,omitempty"`
}

// ObligationDefinitionVersion is one immutable version of a definition.
type ObligationDefinitionVersion struct {
	ObligationDefinitionID string    `json:"obligation_definition_id"`
	Version                int       `json:"version"`
	JurisdictionID         string    `json:"jurisdiction_id"`
	ObligationType         string    `json:"obligation_type"`
	ObligationSourceType   string    `json:"obligation_source_type"`
	ObligationSourceID     string    `json:"obligation_source_id"`
	SourceReference        string    `json:"source_reference"`
	SeverityLevel          string    `json:"severity_level"`
	ResponsibleFunction    string    `json:"responsible_function"`
	Description            string    `json:"description"`
	ChangeReason           string    `json:"change_reason"`
	CreatedAt              time.Time `json:"created_at"`
	CreatedByPrincipalID   string    `json:"created_by_principal_id"`
}

// DefinitionContent is the versioned part of a definition, as written.
type DefinitionContent struct {
	JurisdictionID       string
	ObligationType       string
	ObligationSourceType string
	ObligationSourceID   string
	SourceReference      string
	SeverityLevel        string
	ResponsibleFunction  string
	Description          string
}

// CreateDefinitionParams creates a definition at version 1.
type CreateDefinitionParams struct {
	DefinitionCode       string
	Content              DefinitionContent
	CreatedByPrincipalID string
	CorrelationID        string
}

// NewDefinitionVersionParams supersedes the current version.
type NewDefinitionVersionParams struct {
	ObligationDefinitionID string
	ExpectedVersion        int
	Content                DefinitionContent
	ChangeReason           string
	ActorPrincipalID       string
	CorrelationID          string
}

// ObligationEntityMapping binds a definition to a legal entity over an interval.
type ObligationEntityMapping struct {
	MappingID              string     `json:"mapping_id"`
	ObligationDefinitionID string     `json:"obligation_definition_id"`
	LegalEntityID          string     `json:"legal_entity_id"`
	EffectiveFrom          time.Time  `json:"effective_from"`
	EffectiveTo            *time.Time `json:"effective_to,omitempty"`
	CreatedAt              time.Time  `json:"created_at"`
	CreatedByPrincipalID   string     `json:"created_by_principal_id"`
	EndedByPrincipalID     *string    `json:"ended_by_principal_id,omitempty"`
}

// CreateMappingParams opens a mapping.
type CreateMappingParams struct {
	ObligationDefinitionID string
	LegalEntityID          string
	EffectiveFrom          time.Time
	ActorPrincipalID       string
	CorrelationID          string
}

// UpdateObligationParams changes an obligation's mutable attributes under
// If-Match. A nil field is left unchanged.
type UpdateObligationParams struct {
	ObligationID        string
	ExpectedVersion     int
	DueDate             *time.Time
	SeverityLevel       *string
	ResponsibleFunction *string
	// Title, Description, OwnerPrincipalID (000018). A pointer to "" clears
	// Description; Title and OwnerPrincipalID cannot be blanked once set.
	Title            *string
	Description      *string
	OwnerPrincipalID *string
	ActorPrincipalID string
	CorrelationID    string
}

// FilingStatuses is the FilingRequirement lifecycle (Doc 04 §13.1
// filing_status). SCHEDULED/DRAFT_READY/CONFIRMED/OVERDUE are filing-tracker-
// svc parity additions (migration 000013, WFC-05 consolidation): its own
// pre-filing states precede the original PENDING/IN_PREPARATION machine, and
// CONFIRMED is its own post-acceptance confirmation step, distinct from this
// service's pre-existing ACCEPTED. Every pre-existing edge is unchanged.
var FilingStatuses = map[string][]string{
	"PENDING":        {"IN_PREPARATION", "SUBMITTED", "SCHEDULED", "WITHDRAWN"},
	"IN_PREPARATION": {"SUBMITTED", "SCHEDULED", "WITHDRAWN"},
	"SCHEDULED":      {"DRAFT_READY", "SUBMITTED", "OVERDUE", "WITHDRAWN"},
	"DRAFT_READY":    {"SUBMITTED", "OVERDUE", "WITHDRAWN"},
	"OVERDUE":        {"DRAFT_READY", "SUBMITTED", "WITHDRAWN"},
	"SUBMITTED":      {"ACCEPTED", "REJECTED", "CONFIRMED"},
	"REJECTED":       {"IN_PREPARATION", "SUBMITTED", "WITHDRAWN"},
	"ACCEPTED":       {"CONFIRMED"},
	"CONFIRMED":      {},
	"WITHDRAWN":      {},
}

// UpdateFilingStatusParams moves a filing requirement along its lifecycle.
type UpdateFilingStatusParams struct {
	ObligationID        string
	FilingRequirementID string
	NewStatus           string
	Reason              string
	ExpectedVersion     int
	ActorPrincipalID    string
	CorrelationID       string
}

// FilingTransition is one append-only step of a filing requirement.
type FilingTransition struct {
	TransitionID        string    `json:"transition_id"`
	FilingRequirementID string    `json:"filing_requirement_id"`
	FromStatus          string    `json:"from_status"`
	ToStatus            string    `json:"to_status"`
	Reason              *string   `json:"reason,omitempty"`
	ActorPrincipalID    string    `json:"actor_principal_id"`
	CorrelationID       string    `json:"correlation_id"`
	CreatedAt           time.Time `json:"created_at"`
}

// ObligationStatuses are the values obligation_status may take on a LEGACY
// obligation (lifecycle_model = LEGACY).
var ObligationStatuses = map[string]bool{"OPEN": true, "IN_PROGRESS": true, "OVERDUE": true, "CLOSED": true}

// ObligationTransitions enumerates the obligation_status state machine.
// CLOSED is terminal: never a key. Enforced in the store under a row lock.
var ObligationTransitions = map[string][]string{
	"OPEN":        {"IN_PROGRESS", "OVERDUE", "CLOSED"},
	"IN_PROGRESS": {"OVERDUE", "CLOSED"},
	"OVERDUE":     {"CLOSED"},
}

// ExtendedObligationStatuses are the values obligation_status may take on an
// EXTENDED (WFC-05) obligation. IN_PROGRESS is shared with the LEGACY set by
// coincidence of naming, not meaning — the two machines never interoperate.
var ExtendedObligationStatuses = map[string]bool{
	ExtendedStatusCandidate: true, ExtendedStatusPlanned: true, ExtendedStatusActive: true,
	ExtendedStatusDueSoon: true, ExtendedStatusDue: true, ExtendedStatusOverdue: true,
	ExtendedStatusFulfilled: true, ExtendedStatusWaived: true, ExtendedStatusNotApplicable: true,
	ExtendedStatusSuperseded: true, ExtendedStatusInProgress: true, ExtendedStatusBreached: true,
	ExtendedStatusDisputed: true,
}

// ExtendedTransitions enumerates the WFC-05 (spec §7.2) obligation_status
// state machine of an EXTENDED obligation; store.TransitionExtended enforces
// it under a row lock and available-actions offers it. FULFILLED, WAIVED,
// NOT_APPLICABLE and SUPERSEDED are terminal (never a key). BREACHED and
// DISPUTED (obligation-tracking-svc parity) are not: a breach can still be
// disputed, and a dispute resolved back into the live clock.
var ExtendedTransitions = map[string][]string{
	ExtendedStatusCandidate: {ExtendedStatusPlanned, ExtendedStatusSuperseded},
	ExtendedStatusPlanned:   {ExtendedStatusActive, ExtendedStatusSuperseded, ExtendedStatusNotApplicable},
	ExtendedStatusActive: {
		ExtendedStatusDueSoon, ExtendedStatusDue, ExtendedStatusOverdue,
		ExtendedStatusInProgress, ExtendedStatusFulfilled, ExtendedStatusWaived,
		ExtendedStatusNotApplicable, ExtendedStatusSuperseded,
	},
	ExtendedStatusDueSoon: {
		ExtendedStatusDue, ExtendedStatusOverdue, ExtendedStatusInProgress,
		ExtendedStatusFulfilled, ExtendedStatusWaived, ExtendedStatusNotApplicable,
	},
	ExtendedStatusDue: {
		ExtendedStatusOverdue, ExtendedStatusInProgress, ExtendedStatusFulfilled,
		ExtendedStatusWaived, ExtendedStatusNotApplicable,
	},
	ExtendedStatusOverdue: {
		ExtendedStatusInProgress, ExtendedStatusFulfilled, ExtendedStatusWaived,
		ExtendedStatusBreached,
	},
	ExtendedStatusInProgress: {
		ExtendedStatusFulfilled, ExtendedStatusWaived, ExtendedStatusBreached,
		ExtendedStatusDisputed,
	},
	ExtendedStatusBreached: {ExtendedStatusDisputed, ExtendedStatusFulfilled, ExtendedStatusWaived},
	ExtendedStatusDisputed: {ExtendedStatusInProgress, ExtendedStatusFulfilled, ExtendedStatusWaived},
}

// finalObligationStatuses: no move leaves them, and the obligation's
// attributes, controls and work are closed with it. CLOSED is the LEGACY
// one; the other four are EXTENDED's (the names never overlap). "Final" used
// to be spelled "CLOSED" everywhere, so a SUPERSEDED obligation could still be
// edited and counted as an open duty (live test 21 Dec 2026).
var finalObligationStatuses = map[string]bool{
	"CLOSED":                    true,
	ExtendedStatusFulfilled:     true,
	ExtendedStatusWaived:        true,
	ExtendedStatusNotApplicable: true,
	ExtendedStatusSuperseded:    true,
}

// IsFinalObligationStatus reports whether an obligation in this status is
// final, under either lifecycle model.
func IsFinalObligationStatus(status string) bool { return finalObligationStatuses[status] }

// IsOpenDuty reports whether an obligation in this status is something the
// entity still owes: not final, and not an unvalidated AI candidate (000013:
// "A CANDIDATE obligation is not yet real and must never be counted as an
// open duty until validated").
func IsOpenDuty(status string) bool {
	return !finalObligationStatuses[status] && status != ExtendedStatusCandidate
}

// AnyObligationStatus reports whether status is valid under either lifecycle
// model — used where a single query filter (e.g. ListObligations) may name
// either, since the two coexist in one table.
func AnyObligationStatus(status string) bool {
	return ObligationStatuses[status] || ExtendedObligationStatuses[status]
}

// ApplicabilityDecisionValues are the decisions that may be stored. UNASSESSED
// is the absence of a decision and is never stored (000006 CHECK).
var ApplicabilityDecisionValues = map[string]bool{"APPLICABLE": true, "NOT_APPLICABLE": true, "UNCERTAIN": true}

var (
	ErrObligationIDConflict      = errorString("obligation_id already in use")
	ErrFilingRequirementNotFound = errorString("filing requirement not found")
	ErrDefinitionNotFound        = errorString("obligation definition not found")
	ErrDefinitionRetired         = errorString("obligation definition is retired")
	ErrDefinitionCodeConflict    = errorString("definition_code already exists with different content")
	ErrMappingNotFound           = errorString("entity mapping not found")
	ErrMappingExists             = errorString("an open mapping already binds this definition to the entity")
	ErrEntityNotMapped           = errorString("the definition is not mapped to this legal entity")
	ErrObligationClosed          = errorString("obligation is closed")
	ErrLegalEntityNotFound       = errorString("legal entity does not exist in this tenant")
	ErrRegistryUnavailable       = errorString("tenant-entity-registry-svc unavailable")

	// ErrSubmissionEvidenceRequired is returned when SubmitFiling is called
	// without a submission_reference — a submission is a governed event, not
	// a bare status flip (filing-tracker-svc parity).
	ErrSubmissionEvidenceRequired = errorString("submission_reference is required to submit a filing")

	// ErrConfirmationEvidenceRequired is returned when ConfirmFiling is called
	// without a confirmation_reference.
	ErrConfirmationEvidenceRequired = errorString("confirmation_reference is required to confirm a filing")
)
