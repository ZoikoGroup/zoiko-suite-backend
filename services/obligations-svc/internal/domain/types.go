// Package domain contains the authoritative domain types for obligations-svc.
//
// obligation_source_type, obligation_type, obligation_status, and
// severity_level are all plain strings — no Go enums, iota, or switch/case
// branches in validation logic. New values are added via data only, no code
// change required, same doctrine as policy-svc's policy_type and
// jurisdiction-rules-svc's jurisdiction_type/rule_domain fields. Only the
// obligation_status state-machine transition check switches on status
// values, since that's an actual state machine, not an open-ended tag.
package domain

import "time"

// Obligation tracks a single statutory, regulatory, contractual, or internal
// policy obligation linked to an operational action.
//
// Critical constraint (03-microservices.md §8.5): every obligation must be
// entity-bound (LegalEntityID) and jurisdiction-bound (JurisdictionID) —
// neither field may ever be empty.
//
// Critical enhancement — "Atomic Linking": every obligation must be able to
// point to its originating source (a contract clause, filing rule, policy
// mandate, or jurisdiction rule reference). SourceReference is required for
// exactly this reason and must never be empty.
//
// Spec §8.5: "Owns: obligation-to-workflow mappings" — workflow_id links to
// a workflow & approvals service instance.
//
// No hard-delete: an obligation is closed via an ObligationStatus transition
// to CLOSED (ClosedAt stamped), never deleted.
type Obligation struct {
	ObligationID string `json:"obligation_id"`

	LegalEntityID  string `json:"legal_entity_id"`
	JurisdictionID string `json:"jurisdiction_id"`

	// WorkflowID links this obligation to a workflow instance in the
	// workflow & approvals service. Optional — not all obligations are
	// workflow-driven.
	WorkflowID *string `json:"workflow_id,omitempty"`

	// ObligationSourceType/ObligationSourceID identify the originating
	// record (e.g. "CONTRACT_CLAUSE", "FILING_RULE", "POLICY_MANDATE",
	// "JURISDICTION_RULE") in whatever service owns that source. Not a
	// foreign key — the source may live in a different service entirely.
	ObligationSourceType string `json:"obligation_source_type"`
	ObligationSourceID   string `json:"obligation_source_id"`

	// ObligationCode is a stable, human-readable identifier and the
	// idempotent creation dedup key — DATA ONLY, never a code switch/case.
	ObligationCode string `json:"obligation_code"`

	// ObligationType is a VARCHAR tag stored as data (e.g. "FILING",
	// "TAX_PAYMENT", "REGULATORY_REPORT"). New types require a data
	// migration only, never a code change.
	ObligationType string `json:"obligation_type"`

	// ObligationStatus: OPEN | IN_PROGRESS | OVERDUE | CLOSED. This one IS
	// a real state machine — see store.transitionObligationStatus for the
	// enforced legal transitions.
	ObligationStatus string `json:"obligation_status"`

	DueDate time.Time `json:"due_date"`

	// SeverityLevel is data only (e.g. "LOW", "MEDIUM", "HIGH", "CRITICAL").
	SeverityLevel string `json:"severity_level"`

	// ResponsibleFunction is a free-text/data tag identifying the owning
	// business function (e.g. "Finance", "Legal", "Tax").
	ResponsibleFunction string `json:"responsible_function"`

	// SourceReference is the human-readable Atomic Linking reference
	// (e.g. "Contract #4821 Clause 12.3", "IN-GST-FILING-RULE-07").
	// Required, never empty — see doc comment above.
	SourceReference string `json:"source_reference"`

	CreatedAt            time.Time `json:"created_at"`
	CreatedByPrincipalID string    `json:"created_by_principal_id"`

	// UpdatedAt is stamped on every status transition.
	UpdatedAt time.Time `json:"updated_at"`

	// ClosedAt is nil until the obligation transitions to CLOSED, set
	// exactly once, never unset or overwritten afterwards.
	ClosedAt *time.Time `json:"closed_at"`

	// Version is the optimistic locking version. Incremented on every
	// successful update. Used with If-Match header for concurrency control.
	Version int `json:"version"`

	// ObligationDefinitionID and DefinitionVersion pin the definition version
	// the obligation was raised from; both nil for a free-standing obligation.
	ObligationDefinitionID *string `json:"obligation_definition_id,omitempty"`
	DefinitionVersion      *int    `json:"definition_version,omitempty"`

	// ── WFC-05 consolidation (Doc 04 §2.1 / ZS-SVC-R-001 §7) ────────────────
	//
	// LifecycleModel discriminates LEGACY (the original OPEN/IN_PROGRESS/
	// OVERDUE/CLOSED machine below, untouched for any existing caller) from
	// EXTENDED (the WFC-05 9-state machine — see ExtendedObligationStatus*
	// constants and store.extendedTransitions). An obligation is one or the
	// other for its whole life; the field is never reinterpreted in place.
	LifecycleModel string `json:"lifecycle_model"`

	// ClockClass: HARD_LEGAL | REGULATORY | CONTRACTUAL | INTERNAL_SLA |
	// ADVISORY (spec §7.1). Data only.
	ClockClass string `json:"clock_class"`

	// ExtractedByAI marks a CANDIDATE obligation proposed by AI/document
	// extraction rather than entered manually. LEG-07 §9.1: "AI extraction
	// cannot activate obligation without validation" — such an obligation
	// starts at CANDIDATE and may only reach PLANNED via
	// ValidateExtractedObligation.
	ExtractedByAI bool       `json:"extracted_by_ai"`
	ValidatedAt   *time.Time `json:"validated_at,omitempty"`
	ValidatedBy   *string    `json:"validated_by,omitempty"`

	// Due-date provenance (§9.1), certified when the obligation is scheduled
	// into ACTIVE.
	SourceClauseID     *string    `json:"source_clause_id,omitempty"`
	TriggerDescription *string    `json:"trigger_description,omitempty"`
	CalculationMethod  *string    `json:"calculation_method,omitempty"`
	ScheduledAt        *time.Time `json:"scheduled_at,omitempty"`
	ScheduledBy        *string    `json:"scheduled_by,omitempty"`

	DueSoonMarkedAt *time.Time `json:"due_soon_marked_at,omitempty"`
	DueMarkedAt     *time.Time `json:"due_marked_at,omitempty"`
	DueMarkedBy     *string    `json:"due_marked_by,omitempty"`
	InProgressAt    *time.Time `json:"in_progress_at,omitempty"`
	InProgressBy    *string    `json:"in_progress_by,omitempty"`

	FulfilledAt            *time.Time `json:"fulfilled_at,omitempty"`
	FulfilledBy            *string    `json:"fulfilled_by,omitempty"`
	FulfillmentEvidenceRef *string    `json:"fulfillment_evidence_ref,omitempty"`

	WaivedAt                 *time.Time `json:"waived_at,omitempty"`
	WaivedBy                 *string    `json:"waived_by,omitempty"`
	WaiverAuthorityReference *string    `json:"waiver_authority_reference,omitempty"`
	WaiverReasonCode         *string    `json:"waiver_reason_code,omitempty"`

	NotApplicableAt     *time.Time `json:"not_applicable_at,omitempty"`
	NotApplicableBy     *string    `json:"not_applicable_by,omitempty"`
	NotApplicableReason *string    `json:"not_applicable_reason,omitempty"`

	// BreachedAt/By/Note record the fact of breach only. Breach status does
	// not automatically create financial accrual, payment or legal remedy;
	// target domains act separately — enforced by never calling out to any
	// of them from this transition.
	BreachedAt *time.Time `json:"breached_at,omitempty"`
	BreachedBy *string    `json:"breached_by,omitempty"`
	BreachNote *string    `json:"breach_note,omitempty"`

	DisputedAt    *time.Time `json:"disputed_at,omitempty"`
	DisputedBy    *string    `json:"disputed_by,omitempty"`
	DisputeReason *string    `json:"dispute_reason,omitempty"`

	SupersededByObligationID *string `json:"superseded_by_obligation_id,omitempty"`

	EffectiveFrom *time.Time `json:"effective_from,omitempty"`
	EffectiveTo   *time.Time `json:"effective_to,omitempty"`

	// ── Console attributes (migration 000018, 30 Nov 2026) ──────────────────
	//
	// Title and Description say in words what is owed; OwnerPrincipalID is the
	// person accountable for discharging it (ResponsibleFunction stays the
	// owning business function). All three are optional and null on rows
	// recorded before 000018. An edit is a PATCH with If-Match.
	Title            *string `json:"title"`
	Description      *string `json:"description"`
	OwnerPrincipalID *string `json:"owner_principal_id"`
}

// ControlLink records that a policy-svc control evidences an obligation
// (migration 000018). The control stays policy-svc's object: only the link,
// identified by control_ref, is owned here. A link is ended, never deleted.
type ControlLink struct {
	LinkID        string     `json:"link_id"`
	ObligationID  string     `json:"obligation_id"`
	ControlRef    string     `json:"control_ref"`
	ControlTitle  *string    `json:"control_title"`
	LinkedBy      string     `json:"linked_by"`
	LinkedAt      time.Time  `json:"linked_at"`
	CorrelationID *string    `json:"correlation_id,omitempty"`
	EndedAt       *time.Time `json:"ended_at"`
	EndedBy       *string    `json:"ended_by"`
	EndReason     *string    `json:"end_reason"`
}

// LinkControlParams links a control to an obligation.
type LinkControlParams struct {
	ObligationID     string
	ControlRef       string
	ControlTitle     string
	ActorPrincipalID string
	CorrelationID    string
}

// EndControlLinkParams ends a live link.
type EndControlLinkParams struct {
	ObligationID     string
	LinkID           string
	Reason           string
	ActorPrincipalID string
	CorrelationID    string
}

// Lifecycle models.
const (
	LifecycleModelLegacy   = "LEGACY"
	LifecycleModelExtended = "EXTENDED"
)

// Clock classes (spec §7.1).
const (
	ClockClassHardLegal   = "HARD_LEGAL"
	ClockClassRegulatory  = "REGULATORY"
	ClockClassContractual = "CONTRACTUAL"
	ClockClassInternalSLA = "INTERNAL_SLA"
	ClockClassAdvisory    = "ADVISORY"
)

// Extended (WFC-05) obligation_status values — spec §7.2's 9-state model
// plus CANDIDATE. Only legal when LifecycleModel == LifecycleModelExtended;
// the LEGACY OPEN/IN_PROGRESS/OVERDUE/CLOSED machine is entirely separate
// and store.legalTransitions is unchanged by these.
const (
	ExtendedStatusCandidate     = "CANDIDATE"
	ExtendedStatusPlanned       = "PLANNED"
	ExtendedStatusActive        = "ACTIVE"
	ExtendedStatusDueSoon       = "DUE_SOON"
	ExtendedStatusDue           = "DUE"
	ExtendedStatusOverdue       = "OVERDUE"
	ExtendedStatusFulfilled     = "FULFILLED"
	ExtendedStatusWaived        = "WAIVED"
	ExtendedStatusNotApplicable = "NOT_APPLICABLE"
	ExtendedStatusSuperseded    = "SUPERSEDED"
	// Carried over from obligation-tracking-svc's lifecycle — spec §7.2 does
	// not name these two explicitly, but obligation-tracking-svc's existing
	// callers (contract-derived obligations) rely on them, and dropping them
	// in a consolidation would be a silent capability loss, not a cleanup.
	ExtendedStatusInProgress = "IN_PROGRESS"
	ExtendedStatusBreached   = "BREACHED"
	ExtendedStatusDisputed   = "DISPUTED"
)

// ExtendedTransitionEvidence carries the evidence fields a specific EXTENDED
// transition requires. Only the fields relevant to the target status are
// read; the others are ignored. Validated against the target status by
// store.TransitionExtended — e.g. ExtendedStatusWaived requires
// WaiverAuthorityReference and WaiverReasonCode both non-empty, per spec
// §7.1 "Waiver ... cannot be a hidden admin toggle".
//
// The json tags are the documented wire names (openapi TransitionExtendedRequest).
// Until 30 Nov 2026 the struct had none, so the handler's strict decoder
// refused every documented snake_case body as invalid_json and only Go field
// names were accepted.
type ExtendedTransitionEvidence struct {
	TriggerDescription       string `json:"trigger_description,omitempty"`
	CalculationMethod        string `json:"calculation_method,omitempty"`
	SourceClauseID           string `json:"source_clause_id,omitempty"`
	FulfillmentEvidenceRef   string `json:"fulfillment_evidence_ref,omitempty"`
	WaiverAuthorityReference string `json:"waiver_authority_reference,omitempty"`
	WaiverReasonCode         string `json:"waiver_reason_code,omitempty"`
	NotApplicableReason      string `json:"not_applicable_reason,omitempty"`
	BreachNote               string `json:"breach_note,omitempty"`
	DisputeReason            string `json:"dispute_reason,omitempty"`
	SupersededByObligationID string `json:"superseded_by_obligation_id,omitempty"`
}

// FilingRequirement is a filing obligation scoped under a parent Obligation.
type FilingRequirement struct {
	FilingRequirementID string `json:"filing_requirement_id"`
	ObligationID        string `json:"obligation_id"`

	FilingType        string `json:"filing_type"`
	FilingAuthority   string `json:"filing_authority"`
	SubmissionChannel string `json:"submission_channel"`

	// FilingStatus follows FilingStatuses: PENDING → IN_PREPARATION →
	// SUBMITTED → ACCEPTED | REJECTED, with WITHDRAWN as an exit.
	FilingStatus string `json:"filing_status"`

	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	RowVersion int       `json:"row_version"`

	// ── filing-tracker-svc parity (migration 000013) ──────────────────────
	JurisdictionID *string    `json:"jurisdiction_id,omitempty"`
	PeriodKey      *string    `json:"period_key,omitempty"`
	DueDate        *time.Time `json:"due_date,omitempty"`

	SubmissionReference *string    `json:"submission_reference,omitempty"`
	SubmittedAt         *time.Time `json:"submitted_at,omitempty"`
	SubmittedBy         *string    `json:"submitted_by,omitempty"`

	ConfirmationReference *string    `json:"confirmation_reference,omitempty"`
	ConfirmedAt           *time.Time `json:"confirmed_at,omitempty"`

	RejectionReason *string `json:"rejection_reason,omitempty"`
	Notes           *string `json:"notes,omitempty"`
}

// CreateObligationParams holds input parameters for creating an obligation.
type CreateObligationParams struct {
	ObligationID         string    `json:"obligation_id"`
	LegalEntityID        string    `json:"legal_entity_id"`
	JurisdictionID       string    `json:"jurisdiction_id"`
	ObligationSourceType string    `json:"obligation_source_type"`
	ObligationSourceID   string    `json:"obligation_source_id"`
	ObligationCode       string    `json:"obligation_code"`
	ObligationType       string    `json:"obligation_type"`
	DueDate              time.Time `json:"due_date"`
	SeverityLevel        string    `json:"severity_level"`
	ResponsibleFunction  string    `json:"responsible_function"`
	SourceReference      string    `json:"source_reference"`
	CreatedByPrincipalID string    `json:"created_by_principal_id"`
	WorkflowID           *string   `json:"workflow_id,omitempty"`
	// CorrelationID is the caller's trace id. The store uses it to write the
	// obligation.created outbox record in the same transaction as the insert.
	CorrelationID string `json:"-"`

	// ObligationDefinitionID raises the obligation from a definition; the
	// store pins the definition's current version and refuses an entity the
	// definition is not mapped to.
	ObligationDefinitionID string `json:"-"`
	DefinitionVersion      int    `json:"-"`

	// ── WFC-05 consolidation ─────────────────────────────────────────────
	// LifecycleModel: empty defaults to LifecycleModelLegacy in the store —
	// every existing caller that does not set this field gets byte-for-byte
	// the same behavior as before this field existed.
	LifecycleModel     string  `json:"lifecycle_model,omitempty"`
	ClockClass         string  `json:"clock_class,omitempty"`
	ExtractedByAI      bool    `json:"extracted_by_ai,omitempty"`
	SourceClauseID     string  `json:"source_clause_id,omitempty"`
	TriggerDescription string  `json:"trigger_description,omitempty"`
	CalculationMethod  string  `json:"calculation_method,omitempty"`
	EffectiveFrom      *time.Time `json:"effective_from,omitempty"`
	EffectiveTo        *time.Time `json:"effective_to,omitempty"`

	// Title, Description, OwnerPrincipalID (000018): optional; empty = null.
	Title            string `json:"title,omitempty"`
	Description      string `json:"description,omitempty"`
	OwnerPrincipalID string `json:"owner_principal_id,omitempty"`
}

// BackfillObligationParams reconstructs one historical obligation row exactly
// as a duplicate service (obligation-tracking-svc) recorded it, for the
// WFC-05 consolidation backfill (cmd/migrate-duplicates). Deliberately NOT
// routed through CreateObligation/TransitionExtended: those enforce today's
// live-command evidence rules (e.g. ACTIVE requires trigger_description +
// calculation_method), and a historical row may predate a rule that did not
// exist when it was written. A backfill preserves fact, it does not re-certify
// it. ObligationID must be a caller-supplied, deterministic UUID (derived from
// the source service name + its own id) so re-running the tool is naturally
// idempotent on ON CONFLICT (obligation_id) DO NOTHING — no separate dedup
// table needed.
type BackfillObligationParams struct {
	Obligation
	CorrelationID string
}

// BackfillFilingRequirementParams reconstructs one historical filing
// requirement row from filing-tracker-svc. Unlike obligation-tracking-svc,
// filing-tracker-svc's filing_requirements are flat — not scoped under any
// obligation — so the backfill synthesizes a parent obligation alongside each
// one (see cmd/migrate-duplicates); ObligationID here is that synthesized
// parent's id, not the filing's own.
type BackfillFilingRequirementParams struct {
	FilingRequirement
	CorrelationID string
}

// ListObligationsFilter holds optional filters for querying obligations.
// Zero-value (empty string / nil) fields are not applied.
type ListObligationsFilter struct {
	// TenantID is optional on the filter and mandatory in the store, which
	// reads it from the request context. Supplying a different one here is
	// refused: a filter may narrow a read, never widen it to another tenant.
	TenantID       string
	LegalEntityID  string
	JurisdictionID string
	ObligationType string
	Status         string
	DueBefore      *time.Time
	DueAfter       *time.Time
	// OwnerPrincipalID narrows to one accountable person (000018).
	OwnerPrincipalID string

	// Limit and Offset bound the register read. It was unbounded — every
	// obligation a tenant had ever recorded, in one response, forever.
	Limit  int
	Offset int

	// AfterCreatedAt / AfterID continue a keyset (cursor) read after the last
	// row of the previous page, in the list's created_at DESC, id DESC order.
	AfterCreatedAt *time.Time
	AfterID        string
}

// CreateFilingRequirementParams holds input parameters for creating a
// filing requirement under an obligation.
type CreateFilingRequirementParams struct {
	FilingRequirementID string
	ObligationID        string
	FilingType          string
	FilingAuthority     string
	SubmissionChannel   string

	// ── filing-tracker-svc parity (migration 000013) ──────────────────────
	// All optional: an empty JurisdictionID/PeriodKey or nil DueDate leaves
	// the corresponding column NULL, same as a caller that predates them.
	JurisdictionID string
	PeriodKey      string
	DueDate        *time.Time
}

// SubmitFilingParams records a filing submission. SubmissionReference is
// mandatory evidence, not a bare status flip.
type SubmitFilingParams struct {
	ObligationID        string
	FilingRequirementID string
	SubmissionReference string
	ExpectedVersion     int
	ActorPrincipalID    string
	CorrelationID       string
}

// ConfirmFilingParams records confirmation of a filing's receipt/acceptance.
// ConfirmationReference is mandatory evidence.
type ConfirmFilingParams struct {
	ObligationID           string
	FilingRequirementID    string
	ConfirmationReference  string
	ExpectedVersion        int
	ActorPrincipalID       string
	CorrelationID          string
}

// ErrObligationNotFound is returned when an obligation_id does not exist.
var ErrObligationNotFound = errorString("obligation not found")

// ErrInvalidTransition is returned when an obligation_status transition is
// illegal per the state machine (e.g. transitioning out of CLOSED).
var ErrInvalidTransition = errorString("invalid obligation status transition")

// ErrConflict is returned when an idempotent creation request matches an
// existing record's dedup key but has differing attributes (409 Conflict).
var ErrConflict = errorString("conflict: record already exists with differing attributes")

// ErrStoreUnavailable is returned when the database cannot be reached.
// Callers must fail-closed — treat as unavailable, not as "not found".
var ErrStoreUnavailable = errorString("obligations store unavailable")

// ErrJurisdictionNotFound is returned when JurisdictionID does not resolve
// against jurisdiction-rules-svc.
var ErrJurisdictionNotFound = errorString("jurisdiction not found")

// ErrJurisdictionServiceUnavailable is returned when jurisdiction-rules-svc
// cannot be reached to validate JurisdictionID.
var ErrJurisdictionServiceUnavailable = errorString("jurisdiction-rules-svc unavailable")

// ErrRulePackNotCertified accompanies ErrJurisdictionServiceUnavailable when jurisdiction-rules-svc answered that it
// could not verify the released pack a rule would come from (pack_unverified): the rule is not certified, which is
// not the same as the service being down.
var ErrRulePackNotCertified = errorString("jurisdiction rule pack is not verified")

// ErrTenantMissing is returned when a request carries no X-Tenant-Id. It is an
// unscoped request, refused rather than defaulted to some shared bucket.
var ErrTenantMissing = errorString("tenant scope missing")

// ErrAuthorizationDenied is returned when authorization-svc answers DENIED.
var ErrAuthorizationDenied = errorString("not authorized for this obligation action")

// ErrAuthorizationUnavailable is returned when authorization-svc cannot be
// reached or gives an answer this service cannot read. Mutations fail closed.
var ErrAuthorizationUnavailable = errorString("authorization service unavailable")

// ErrInvalidIdentifier is what a malformed UUID becomes. obligation_id and the
// entity/jurisdiction ids are uuid columns, so a mistyped one dies inside the
// driver as SQLSTATE 22P02 before any row is examined — and used to surface as
// 503 store_unavailable, an outage status for a typo in a URL.
var ErrInvalidIdentifier = errorString("identifier is not a valid UUID")

// ErrVersionMismatch is returned when an optimistic locking check fails
// (expected_version/If-Match header value doesn't match current version).
var ErrVersionMismatch = errorString("version mismatch: the resource has been modified by another request")

// ErrIdempotencyKeyConflict is returned when an Idempotency-Key is reused
// with a different request payload.
var ErrIdempotencyKeyConflict = errorString("idempotency key conflict: key already used with different request")

// ErrIdentityMissing is returned when a request carries no X-Principal-Id.
var ErrIdentityMissing = errorString("identity missing")

// ErrForbidden is returned when authorization check fails (403).
var ErrForbidden = errorString("forbidden")

// ErrMissingField is returned when a required field is missing from the request.
var ErrMissingField = errorString("missing field")

// ErrInvalidField is returned when a field value is invalid.
var ErrInvalidField = errorString("invalid field")

// ErrInvalidJSON is returned when the request body is not valid JSON.
var ErrInvalidJSON = errorString("invalid JSON")

// ErrUnknownField is returned when the request contains unknown fields.
var ErrUnknownField = errorString("unknown field")

// ErrRequestTooLarge is returned when the request body exceeds the size limit.
var ErrRequestTooLarge = errorString("request too large")

// ErrInvalidLimit is returned when the limit query parameter is invalid.
var ErrInvalidLimit = errorString("invalid limit")

// ErrInvalidOffset is returned when the offset query parameter is invalid.
var ErrInvalidOffset = errorString("invalid offset")

// ErrInvalidIfMatch is returned when the If-Match header is invalid.
var ErrInvalidIfMatch = errorString("invalid If-Match header")

// ErrEnvelopeIncomplete is returned when the envelope validation fails.
var ErrEnvelopeIncomplete = errorString("envelope incomplete")

// ErrWorkflowAlreadyLinked is returned when an obligation is already linked to a workflow.
var ErrWorkflowAlreadyLinked = errorString("workflow already linked")

// ErrWorkflowNotLinked is returned when an obligation is not linked to a workflow.
var ErrWorkflowNotLinked = errorString("workflow not linked")

// ErrCreatedByMismatch is returned when created_by_principal_id doesn't match the authenticated principal.
var ErrCreatedByMismatch = errorString("created_by mismatch")

// ErrLegalEntityMismatch is returned when X-Legal-Entity-Id doesn't match body legal_entity_id.
var ErrLegalEntityMismatch = errorString("legal entity mismatch")

// ── WFC-05 consolidation errors ──────────────────────────────────────────

// ErrWrongLifecycleModel is returned when an EXTENDED-only command targets a
// LEGACY obligation, or vice versa. The two machines never interoperate.
var ErrWrongLifecycleModel = errorString("obligation does not use this lifecycle model")

// ErrNotCandidate is returned when ValidateExtractedObligation is called on
// an obligation not currently CANDIDATE (e.g. already validated, or never
// AI-extracted).
var ErrNotCandidate = errorString("obligation is not a candidate awaiting validation")

// ErrAmbiguousDueDateBasis is returned when an obligation is scheduled into
// ACTIVE without both a trigger description and a calculation method.
// LEG-07 §9: "trigger/date ambiguity blocks due-date certification."
var ErrAmbiguousDueDateBasis = errorString("trigger_description and calculation_method are required to certify a due date")

// ErrWaiverEvidenceRequired is returned when WAIVED is requested without
// both a waiver authority reference and a reason code. Spec §7.1: "Waiver
// ... requires policy authority, reason code, approver and evidence; cannot
// be a hidden admin toggle."
var ErrWaiverEvidenceRequired = errorString("waiver_authority_reference and waiver_reason_code are required")

// ErrFulfilmentEvidenceRequired is returned when FULFILLED is requested
// without an evidence reference. R-001 R-INV-14: FULFILLED requires evidence.
var ErrFulfilmentEvidenceRequired = errorString("fulfillment_evidence_ref is required")

// ErrNotApplicableEvidenceRequired is returned when NOT_APPLICABLE is
// requested without a reason. Spec §7.1: "decision evidence mandatory."
var ErrNotApplicableEvidenceRequired = errorString("not_applicable_reason is required")

// ErrSuccessorRequired is returned when SUPERSEDED names no successor. Spec
// §7.1: "Supersession: recalculation/new governing rule creates successor
// link; old due date remains reconstructable."
var ErrSuccessorRequired = errorString("superseded_by_obligation_id is required")

// ErrSuccessorNotFound: the named successor is not an obligation of this tenant.
var ErrSuccessorNotFound = errorString("the successor obligation does not exist in this tenant")

// ErrBreachNoteRequired is returned when BREACHED is requested without a
// note saying what was breached: a breach is a recorded fact (000013).
var ErrBreachNoteRequired = errorString("breach_note is required")

// ErrDisputeReasonRequired is returned when DISPUTED is requested without
// the reason for the dispute.
var ErrDisputeReasonRequired = errorString("dispute_reason is required")

// ErrControlNotFound: policy-svc holds no control with that control_ref.
var ErrControlNotFound = errorString("control not found in policy-svc")

// ErrPolicyServiceUnavailable: policy-svc could not confirm the control. A
// link is refused rather than recorded against an unverified control.
var ErrPolicyServiceUnavailable = errorString("policy-svc unavailable")

// ErrControlLinkNotFound: no such link under this obligation.
var ErrControlLinkNotFound = errorString("control link not found")

// ErrControlLinkExists: the control is already linked (live) to the obligation.
var ErrControlLinkExists = errorString("control already linked to this obligation")

// ErrControlLinkEnded: the link was already ended.
var ErrControlLinkEnded = errorString("control link already ended")

type errorString string

func (e errorString) Error() string { return string(e) }

// ListFilingRequirementsFilter holds optional filters for querying filing requirements.
type ListFilingRequirementsFilter struct {
	ObligationID   string
	Limit          int
	Offset         int
	AfterCreatedAt *time.Time
	AfterID        string
}
