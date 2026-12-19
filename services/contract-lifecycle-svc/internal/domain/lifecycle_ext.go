package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-05 completion (migration 000023): approval trail, version comparison, executed artifact, parties,
// novation, policy-driven reviews, clause links, approval invalidation and archive.

var (
	ErrDocumentDigestChanged    = errors.New("the document presented at execution is not the one that was approved; the approval has been invalidated")
	ErrDocumentDigestRequired   = errors.New("document_hash is required: an approved document digest is sealed on this contract")
	ErrApprovalNotInvalidatable = errors.New("only an APPROVED contract has an approval to invalidate")
	ErrNotExecuted              = errors.New("the contract has not been executed")
	ErrNovationStatus           = errors.New("only an EFFECTIVE contract can be assigned or novated")
	ErrReviewsOutstanding       = errors.New("required reviews are not approved for this version of the contract")
	ErrReviewNotFound           = errors.New("review not found")
	ErrReviewNotDecidable       = errors.New("review has already been decided")
	ErrReviewSelfDecision       = errors.New("the principal who requested a review may not decide it")
	ErrReviewContractStatus     = errors.New("reviews can only be requested while the contract is DRAFT or REVIEW")
	ErrReviewDuplicate          = errors.New("a review of this kind is already requested for this version")
	ErrPolicyNotFound           = errors.New("review policy not found")
	ErrPartyNotFound            = errors.New("party not found")
	ErrPartyEnded               = errors.New("party has already ended")
	ErrClauseLinkNotFound       = errors.New("clause link not found")
	ErrClauseLinkDuplicate      = errors.New("this clause is already linked to the contract")
	ErrClauseLinkContractState  = errors.New("clauses can only be linked or removed while the contract is DRAFT or REVIEW; after approval the clause set is part of the approved version")
	ErrClauseNotUsable          = errors.New("a linked clause is not active or was not found; remove it or replace it before approval")
	ErrArchiveStatus            = errors.New("only a TERMINATED or EXPIRED contract can be archived")
	ErrVersionNotFound          = errors.New("contract version not found")
)

// InvalidFact is a request that is wrong in itself (400).
type InvalidFact string

func (e InvalidFact) Error() string { return string(e) }

// ---- approval trail ----

type TrailEvent string

const (
	TrailSubmitted           TrailEvent = "SUBMITTED"
	TrailApproved            TrailEvent = "APPROVED"
	TrailApprovalInvalidated TrailEvent = "APPROVAL_INVALIDATED"
	TrailSentForSignature    TrailEvent = "SENT_FOR_SIGNATURE"
	TrailExecuted            TrailEvent = "EXECUTED"
	TrailArchived            TrailEvent = "ARCHIVED"
)

type ApprovalTrailEntry struct {
	TrailID              string     `json:"trail_id"`
	ContractID           string     `json:"contract_id"`
	Event                TrailEvent `json:"event"`
	ActorID              string     `json:"actor_id"`
	ContractVersion      *int       `json:"contract_version,omitempty"`
	GovernanceDecisionID *string    `json:"governance_decision_id,omitempty"`
	DocumentHash         *string    `json:"document_hash,omitempty"`
	Reason               string     `json:"reason,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
}

// ApprovalTrail is the trail plus the reviews that fed the approval.
type ApprovalTrail struct {
	ContractID string               `json:"contract_id"`
	Trail      []ApprovalTrailEntry `json:"trail"`
	Reviews    []ContractReview     `json:"reviews"`
}

// ---- version comparison ----

type FieldChange struct {
	Field string `json:"field"`
	From  any    `json:"from"`
	To    any    `json:"to"`
	// Status is CHANGED, or NOT_CAPTURED when either version was written before commercial terms were captured, so
	// nothing can be said about the field.
	Status string `json:"status"`
}

type VersionComparison struct {
	ContractID  string        `json:"contract_id"`
	FromVersion int           `json:"from_version"`
	ToVersion   int           `json:"to_version"`
	Changes     []FieldChange `json:"changes"`
	Identical   bool          `json:"identical"`
}

// ---- executed artifact ----

type ExecutedArtifact struct {
	ContractID           string    `json:"contract_id"`
	Status               string    `json:"status"`
	ExecutedAt           time.Time `json:"executed_at"`
	SignedBy             *string   `json:"signed_by,omitempty"`
	ExecutionRecordedBy  *string   `json:"execution_recorded_by,omitempty"`
	DocumentVaultID      *string   `json:"document_vault_id,omitempty"`
	DocumentHash         *string   `json:"document_hash,omitempty"`
	ApprovedDocumentHash *string   `json:"approved_document_hash,omitempty"`
	// DigestMatch is true or false when both an approved and an executed digest exist, nil otherwise.
	DigestMatch *bool `json:"digest_match,omitempty"`
	// Integrity is UNVERIFIED: the hash is caller-supplied and the vault is not re-read here.
	Integrity string `json:"integrity"`
	// SignatureEvidence is the e-signature service's answer, or NOT_CONNECTED / UNAVAILABLE.
	SignatureEvidence any    `json:"signature_evidence"`
	SignatureStatus   string `json:"signature_evidence_status"`
	ContractVersion   int    `json:"contract_version"`
}

// ---- parties ----

type PartyRole string

func (r PartyRole) Valid() bool {
	switch r {
	case "COUNTERPARTY", "GUARANTOR", "ASSIGNEE", "SUBCONTRACTOR", "AFFILIATE", "AGENT", "OTHER":
		return true
	}
	return false
}

type ContractParty struct {
	PartyID       string     `json:"party_id"`
	ContractID    string     `json:"contract_id"`
	Role          string     `json:"role"`
	Name          string     `json:"name"`
	PartyRef      *string    `json:"party_ref,omitempty"`
	IdentityCheck string     `json:"identity_check"`
	Source        string     `json:"source"` // CONTRACT_RECORD or PARTY_REGISTER
	Notes         string     `json:"notes,omitempty"`
	CreatedBy     string     `json:"created_by,omitempty"`
	CreatedAt     *time.Time `json:"created_at,omitempty"`
	EndedOn       *string    `json:"ended_on,omitempty"`
	EndedBy       *string    `json:"ended_by,omitempty"`
	EndedReason   *string    `json:"ended_reason,omitempty"`
}

type AddPartyRequest struct {
	Role     string `json:"role"`
	Name     string `json:"name"`
	PartyRef string `json:"party_ref,omitempty"`
	Notes    string `json:"notes,omitempty"`
}

func (r *AddPartyRequest) Validate() error {
	r.Role, r.Name, r.PartyRef = strings.ToUpper(strings.TrimSpace(r.Role)), strings.TrimSpace(r.Name), strings.TrimSpace(r.PartyRef)
	if !PartyRole(r.Role).Valid() {
		return InvalidFact("role must be one of COUNTERPARTY, GUARANTOR, ASSIGNEE, SUBCONTRACTOR, AFFILIATE, AGENT, OTHER")
	}
	if r.Name == "" {
		return InvalidFact("name is required")
	}
	return nil
}

type EndPartyRequest struct {
	EndedOn string `json:"ended_on"`
	Reason  string `json:"reason"`
}

func (r *EndPartyRequest) Validate() error {
	r.EndedOn, r.Reason = strings.TrimSpace(r.EndedOn), strings.TrimSpace(r.Reason)
	if _, err := time.Parse("2006-01-02", r.EndedOn); err != nil {
		return InvalidFact("ended_on must be a date, YYYY-MM-DD")
	}
	if r.Reason == "" {
		return InvalidFact("reason is required")
	}
	return nil
}

// ---- novation ----

type Novation struct {
	NovationID           string    `json:"novation_id"`
	ContractID           string    `json:"contract_id"`
	Kind                 string    `json:"kind"`
	FromCounterpartyID   string    `json:"from_counterparty_id"`
	FromCounterpartyName string    `json:"from_counterparty_name"`
	ToCounterpartyID     string    `json:"to_counterparty_id"`
	ToCounterpartyName   string    `json:"to_counterparty_name"`
	EffectiveOn          string    `json:"effective_on"`
	Reason               string    `json:"reason"`
	ConsentEvidenceRef   string    `json:"consent_evidence_ref"`
	DocumentVaultID      *string   `json:"document_vault_id,omitempty"`
	ContractVersion      int       `json:"contract_version"`
	RecordedBy           string    `json:"recorded_by"`
	RecordedAt           time.Time `json:"recorded_at"`
}

type NovateRequest struct {
	Kind               string `json:"kind"`
	ToCounterpartyID   string `json:"to_counterparty_id"`
	ToCounterpartyName string `json:"to_counterparty_name"`
	EffectiveOn        string `json:"effective_on"`
	Reason             string `json:"reason"`
	ConsentEvidenceRef string `json:"consent_evidence_ref"`
	DocumentVaultID    string `json:"document_vault_id,omitempty"`
	RecordedBy         string `json:"recorded_by,omitempty"`
}

func (r *NovateRequest) Validate() error {
	r.Kind = strings.ToUpper(strings.TrimSpace(r.Kind))
	if r.Kind == "" {
		r.Kind = "NOVATION"
	}
	if r.Kind != "NOVATION" && r.Kind != "ASSIGNMENT" {
		return InvalidFact("kind must be NOVATION or ASSIGNMENT")
	}
	r.ToCounterpartyID, r.ToCounterpartyName = strings.TrimSpace(r.ToCounterpartyID), strings.TrimSpace(r.ToCounterpartyName)
	r.Reason, r.ConsentEvidenceRef = strings.TrimSpace(r.Reason), strings.TrimSpace(r.ConsentEvidenceRef)
	if r.ToCounterpartyID == "" || r.ToCounterpartyName == "" {
		return InvalidFact("to_counterparty_id and to_counterparty_name are required")
	}
	if r.Reason == "" {
		return InvalidFact("reason is required")
	}
	if r.ConsentEvidenceRef == "" {
		return InvalidFact("consent_evidence_ref is required: cite the signed assignment or novation agreement")
	}
	if _, err := time.Parse("2006-01-02", strings.TrimSpace(r.EffectiveOn)); err != nil {
		return InvalidFact("effective_on must be a date, YYYY-MM-DD")
	}
	r.EffectiveOn = strings.TrimSpace(r.EffectiveOn)
	return nil
}

// ---- invalidate / archive ----

type ContractReasonRequest struct {
	Reason string `json:"reason"`
	By     string `json:"by,omitempty"`
}

func (r *ContractReasonRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return InvalidFact("reason is required")
	}
	return nil
}

// ---- reviews ----

type ReviewKind string

func (k ReviewKind) Valid() bool {
	switch k {
	case "COMMERCIAL", "FINANCE", "TAX", "SECURITY", "PRIVACY", "PROCUREMENT", "JURISDICTION":
		return true
	}
	return false
}

type ReviewPolicy struct {
	PolicyID     string     `json:"policy_id"`
	ContractType *string    `json:"contract_type,omitempty"`
	MinValue     *float64   `json:"min_value,omitempty"`
	ReviewKind   string     `json:"review_kind"`
	CreatedBy    string     `json:"created_by"`
	CreatedAt    time.Time  `json:"created_at"`
	RetiredAt    *time.Time `json:"retired_at,omitempty"`
	RetiredBy    *string    `json:"retired_by,omitempty"`
}

type CreateReviewPolicyRequest struct {
	ContractType string   `json:"contract_type,omitempty"`
	MinValue     *float64 `json:"min_value,omitempty"`
	ReviewKind   string   `json:"review_kind"`
}

func (r *CreateReviewPolicyRequest) Validate() error {
	r.ReviewKind = strings.ToUpper(strings.TrimSpace(r.ReviewKind))
	r.ContractType = strings.ToUpper(strings.TrimSpace(r.ContractType))
	if !ReviewKind(r.ReviewKind).Valid() {
		return InvalidFact("review_kind must be one of COMMERCIAL, FINANCE, TAX, SECURITY, PRIVACY, PROCUREMENT, JURISDICTION")
	}
	if r.MinValue != nil && *r.MinValue < 0 {
		return InvalidFact("min_value cannot be negative")
	}
	return nil
}

type ContractReview struct {
	ReviewID        string     `json:"review_id"`
	ContractID      string     `json:"contract_id"`
	ReviewKind      string     `json:"review_kind"`
	ContractVersion int        `json:"contract_version"`
	Status          string     `json:"status"`
	RequestedBy     string     `json:"requested_by"`
	RequestedAt     time.Time  `json:"requested_at"`
	DecidedBy       *string    `json:"decided_by,omitempty"`
	DecidedAt       *time.Time `json:"decided_at,omitempty"`
	DecisionNote    *string    `json:"decision_note,omitempty"`
}

type RequestReviewRequest struct {
	ReviewKind  string `json:"review_kind"`
	RequestedBy string `json:"requested_by,omitempty"`
}

func (r *RequestReviewRequest) Validate() error {
	r.ReviewKind = strings.ToUpper(strings.TrimSpace(r.ReviewKind))
	if !ReviewKind(r.ReviewKind).Valid() {
		return InvalidFact("review_kind must be one of COMMERCIAL, FINANCE, TAX, SECURITY, PRIVACY, PROCUREMENT, JURISDICTION")
	}
	return nil
}

type DecideReviewRequest struct {
	Decision  string `json:"decision"` // APPROVED or CHANGES_REQUIRED
	Note      string `json:"note"`
	DecidedBy string `json:"decided_by,omitempty"`
}

func (r *DecideReviewRequest) Validate() error {
	r.Decision, r.Note = strings.ToUpper(strings.TrimSpace(r.Decision)), strings.TrimSpace(r.Note)
	if r.Decision != "APPROVED" && r.Decision != "CHANGES_REQUIRED" {
		return InvalidFact("decision must be APPROVED or CHANGES_REQUIRED")
	}
	if r.Note == "" {
		return InvalidFact("note is required")
	}
	return nil
}

// ReviewRequirements is what approval needs for one contract and where it stands.
type ReviewRequirements struct {
	ContractID      string           `json:"contract_id"`
	ContractVersion int              `json:"contract_version"`
	Required        []string         `json:"required"`
	Satisfied       []string         `json:"satisfied"`
	Outstanding     []string         `json:"outstanding"`
	Reviews         []ContractReview `json:"reviews"`
	Policies        []ReviewPolicy   `json:"policies"`
}

// ---- clause links ----

type ContractClause struct {
	LinkID         string     `json:"link_id"`
	ContractID     string     `json:"contract_id"`
	ClauseID       string     `json:"clause_id"`
	ClauseCheck    string     `json:"clause_check"`
	ClauseVersion  *int       `json:"clause_version,omitempty"`
	ClauseStatus   *string    `json:"clause_status,omitempty"`
	ClauseTextHash *string    `json:"clause_text_hash,omitempty"`
	Position       int        `json:"position"`
	LinkedBy       string     `json:"linked_by"`
	LinkedAt       time.Time  `json:"linked_at"`
	RemovedAt      *time.Time `json:"removed_at,omitempty"`
	RemovedBy      *string    `json:"removed_by,omitempty"`
	RemovalReason  *string    `json:"removal_reason,omitempty"`
	// ContractVersion is the version of the contract the clause was linked at.
	ContractVersion *int `json:"contract_version,omitempty"`
	// Deviation says this use of the clause departs from the standard clause text (caller-stated).
	Deviation bool `json:"deviation"`
	// RiskLevel is clause-template-svc's risk_classification for the clause (LOW, MEDIUM, HIGH, CRITICAL), copied
	// read-only. It is present only when RiskCheck is VERIFIED; NOT_CHECKED says why in RiskCheckReason.
	RiskLevel       *string `json:"risk_level,omitempty"`
	RiskCheck       string  `json:"risk_check"`
	RiskCheckReason *string `json:"risk_check_reason,omitempty"`
}

type LinkClauseRequest struct {
	ClauseID  string `json:"clause_id"`
	Position  int    `json:"position,omitempty"`
	Deviation bool   `json:"deviation,omitempty"`
}

func (r *LinkClauseRequest) Validate() error {
	r.ClauseID = strings.TrimSpace(r.ClauseID)
	if r.ClauseID == "" {
		return InvalidFact("clause_id is required")
	}
	if r.Position < 0 {
		return InvalidFact("position cannot be negative")
	}
	return nil
}

// ClauseSnapshot is what clause-template-svc said about a clause when it was linked.
type ClauseSnapshot struct {
	Check    string // NOT_CHECKED, ACTIVE, NOT_ACTIVE, NOT_FOUND
	Version  *int
	Status   *string
	TextHash *string
	// Risk is the clause's risk_classification as clause-template-svc stated it; nil when not read.
	Risk       *string
	RiskReason string // why Risk is nil
}

var ErrPolicyRetired = errors.New("review policy is already retired")

// ClauseUsage is one live link of a clause to a contract, with where that contract stands.
type ClauseUsage struct {
	ContractClause
	ContractTitle  string `json:"contract_title"`
	ContractStatus string `json:"contract_status"`
}

// HighRiskClauseCount counts the live links whose clause was verified HIGH or CRITICAL risk. A link that is
// NOT_CHECKED is not counted: its risk is unknown, not low.
func HighRiskClauseCount(links []ContractClause) int {
	n := 0
	for _, l := range links {
		if l.RemovedAt == nil && l.RiskLevel != nil && (*l.RiskLevel == "HIGH" || *l.RiskLevel == "CRITICAL") {
			n++
		}
	}
	return n
}

// DeviatingClauseCount counts the live links flagged as deviating from the standard clause.
func DeviatingClauseCount(links []ContractClause) int {
	n := 0
	for _, l := range links {
		if l.RemovedAt == nil && l.Deviation {
			n++
		}
	}
	return n
}

// ---- reference checks ----

// Reference kinds a contract carries and that are checked against the service that owns them.
const (
	RefTemplate      = "TEMPLATE"
	RefDocumentVault = "DOCUMENT_VAULT"
	RefJurisdiction  = "JURISDICTION"
)

// Reference check outcomes. NOT_CHECKED always carries a reason; it is never VERIFIED by default.
const (
	RefVerified   = "VERIFIED"
	RefMismatch   = "MISMATCH"
	RefNotChecked = "NOT_CHECKED"
)

// ErrReferenceMismatch: a referenced template, vault document or jurisdiction was found not to be what the
// contract says it is (not found, retired, or a hash that differs). The write is refused with 422.
var ErrReferenceMismatch = errors.New("a reference on the contract does not match the service that owns it")

// ReferenceCheck is what one reference was found to be.
type ReferenceCheck struct {
	CheckID    string    `json:"check_id,omitempty"`
	ContractID string    `json:"contract_id,omitempty"`
	Kind       string    `json:"kind"`
	Value      string    `json:"value"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason,omitempty"`
	CheckedBy  string    `json:"checked_by,omitempty"`
	CheckedAt  time.Time `json:"checked_at,omitempty"`
}

// ReferenceMismatch is the refusal for one or more MISMATCH checks.
type ReferenceMismatch struct{ Checks []ReferenceCheck }

func (e *ReferenceMismatch) Error() string { return ErrReferenceMismatch.Error() }
func (e *ReferenceMismatch) Unwrap() error { return ErrReferenceMismatch }
