package domain

import (
	"encoding/json"
	"errors"
	"time"
)

// Sentinel errors
var (
	ErrContractNotFound           = errors.New("contract not found")
	ErrContractNotDraft           = errors.New("contract is not in DRAFT status")
	ErrContractTerminated         = errors.New("contract is already TERMINATED")
	ErrVersionConflict            = errors.New("contract version conflict")
	ErrGovernanceDecisionRequired = errors.New("governance_decision_id is required to approve a contract")

	// ErrWrongLifecycleStatus means the contract is not in the status a
	// command requires — e.g. ApproveContract called on a contract not in
	// REVIEW.
	ErrWrongLifecycleStatus = errors.New("contract is not in the required status for this action")

	// ErrSelfApprovalNotAllowed enforces LEG-05's named SoD requirement
	// ("self-approval blocked", docs/architecture/original_doc §7): the
	// principal who submitted a contract for review may not be the one who
	// approves it.
	ErrSelfApprovalNotAllowed = errors.New("principal may not approve a contract they submitted for review")

	// ErrSignatureNotSent means RecordExecution was called before
	// SendForSignature — execution evidence with no corresponding
	// signature request is not a real signing event.
	ErrSignatureNotSent = errors.New("signature has not been sent for this contract")

	// ErrTenantMissing means the request carried no X-Tenant-Id. It is an
	// unauthenticated request, not an empty tenant named "default".
	ErrTenantMissing = errors.New("tenant scope missing")

	// ErrActorMismatch means a request body named an actor (created_by,
	// amended_by, …) other than the authenticated principal. The actor of a
	// write is always X-Principal-Id; a body value may only repeat it.
	ErrActorMismatch = errors.New("request body actor does not match the authenticated principal")
)

// ContractType enumerates the kinds of legal agreements supported.
type ContractType string

const (
	ContractTypeVendor      ContractType = "VENDOR"
	ContractTypeEmployment  ContractType = "EMPLOYMENT"
	ContractTypeNDA         ContractType = "NDA"
	ContractTypeMSA         ContractType = "MSA"
	ContractTypeSLA         ContractType = "SLA"
	ContractTypePartnership ContractType = "PARTNERSHIP"
	ContractTypeOther       ContractType = "OTHER"
)

// ContractStatus is the Instrument lifecycle dimension (LEG-05 §2.2/§7).
// It is deliberately NOT a catch-all: signature state lives in
// SignatureStatus, a separate, independently-evolving dimension — see
// migration 000003's doc comment for why one combined field is prohibited.
type ContractStatus string

const (
	ContractStatusDraft      ContractStatus = "DRAFT"
	ContractStatusReview     ContractStatus = "REVIEW"
	ContractStatusApproved   ContractStatus = "APPROVED"
	ContractStatusExecuted   ContractStatus = "EXECUTED"
	ContractStatusEffective  ContractStatus = "EFFECTIVE"
	ContractStatusTerminated ContractStatus = "TERMINATED"
	ContractStatusExpired    ContractStatus = "EXPIRED"
	ContractStatusArchived   ContractStatus = "ARCHIVED"
)

// IsFinal reports whether no further lifecycle command may act on the
// contract.
func (s ContractStatus) IsFinal() bool {
	return s == ContractStatusTerminated || s == ContractStatusExpired || s == ContractStatusArchived
}

// SignatureStatus is the Signature dimension (LEG-05 §2.2), independent of
// ContractStatus: a contract may be APPROVED with signature still SENT, not
// yet COMPLETED.
type SignatureStatus string

const (
	SignatureStatusNotRequested    SignatureStatus = "NOT_REQUESTED"
	SignatureStatusSent            SignatureStatus = "SENT"
	SignatureStatusPartiallySigned SignatureStatus = "PARTIALLY_SIGNED"
	SignatureStatusCompleted       SignatureStatus = "COMPLETED"
	SignatureStatusDeclined        SignatureStatus = "DECLINED"
	SignatureStatusExpired         SignatureStatus = "EXPIRED"
	SignatureStatusPendingUnknown  SignatureStatus = "PENDING_UNKNOWN"
	SignatureStatusVoided          SignatureStatus = "VOIDED"
)

// Contract is the core domain entity representing a legal agreement.
// All material records carry tenant_id, legal_entity_id, and effective dates.
type Contract struct {
	ContractID       string          `json:"contract_id"`
	TenantID         string          `json:"tenant_id"`
	LegalEntityID    string          `json:"legal_entity_id"`
	ContractType     ContractType    `json:"contract_type"`
	Title            string          `json:"title"`
	Description      string          `json:"description,omitempty"`
	CounterpartyID   string          `json:"counterparty_id"`
	CounterpartyName string          `json:"counterparty_name"`
	Status           ContractStatus  `json:"status"`
	SignatureStatus  SignatureStatus `json:"signature_status"`
	Version          int             `json:"version"`
	EffectiveFrom    string          `json:"effective_from"`
	EffectiveTo      *string         `json:"effective_to,omitempty"`
	SubmittedAt      *time.Time      `json:"submitted_at,omitempty"`
	SubmittedBy      *string         `json:"submitted_by,omitempty"`
	ApprovedAt       *time.Time      `json:"approved_at,omitempty"`
	ApprovedBy       *string         `json:"approved_by,omitempty"`
	SignatureSentAt  *time.Time      `json:"signature_sent_at,omitempty"`
	ExecutedAt       *time.Time      `json:"executed_at,omitempty"`
	SignedBy         *string         `json:"signed_by,omitempty"`
	// ExecutionRecordedBy is the authenticated principal that recorded the
	// execution; SignedBy is the signatory named in the signing evidence.
	ExecutionRecordedBy  *string    `json:"execution_recorded_by,omitempty"`
	EffectiveAt          *time.Time `json:"effective_at,omitempty"`
	AmendedAt            *time.Time `json:"amended_at,omitempty"`
	AmendedBy            *string    `json:"amended_by,omitempty"`
	RenewedAt            *time.Time `json:"renewed_at,omitempty"`
	RenewedBy            *string    `json:"renewed_by,omitempty"`
	TerminatedAt         *time.Time `json:"terminated_at,omitempty"`
	TerminatedBy         *string    `json:"terminated_by,omitempty"`
	TerminationNote      *string    `json:"termination_note,omitempty"`
	Currency             string     `json:"currency"`
	TotalValue           float64    `json:"total_value"`
	DocumentVaultID      *string    `json:"document_vault_id,omitempty"`
	GovernanceDecisionID *string    `json:"governance_decision_id,omitempty"`
	// Jurisdiction is the governing-law code (e.g. GB, US-DE); TemplateID is the
	// clause-template-svc template the contract was drafted from (opaque).
	Jurisdiction string `json:"jurisdiction,omitempty"`
	TemplateID   string `json:"template_id,omitempty"`
	// DocumentHash is the sha256 (hex) of the executed document, recorded with
	// DocumentVaultID at execution. Caller-supplied evidence; not re-verified.
	DocumentHash      *string `json:"document_hash,omitempty"`
	AutoRenew         bool    `json:"auto_renew"`
	RenewalNoticeDays *int    `json:"renewal_notice_days,omitempty"`
	// JurisdictionProfile: forum, incorporation jurisdiction, performance location, regulatory regimes and the
	// jurisdiction review state, each its own field. Not columns of contracts (contract_jurisdiction_profiles);
	// the governing law stays Jurisdiction above. Filled on create/get/update responses.
	JurisdictionProfile
	CreatedBy         string  `json:"created_by"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	RowVersion int64 `json:"row_version"`
	// ReferenceChecks is the latest check of each reference the contract carries (template_id, document_vault_id,
	// jurisdiction): VERIFIED, MISMATCH or NOT_CHECKED with a reason. It is read from contract_reference_checks and
	// is not a column of contracts; absent when none has been recorded.
	ReferenceChecks []ReferenceCheck `json:"reference_checks,omitempty"`
	// ExecutionState (NOT_EXECUTED / EXECUTION_EVIDENCE_SUBMITTED / EXECUTED) and ExecutionRecord (how the execution was
	// evidenced: method, policy, evidence, reviewer) are derived on read from contract_execution_* tables; they are not
	// columns of contracts and are distinct from status, signature_status and effective_at.
	ExecutionState  string           `json:"execution_state,omitempty"`
	ExecutionRecord *ExecutionRecord `json:"execution_record,omitempty"`
}

// ContractVersion is an immutable snapshot of a contract at a point in time.
type ContractVersion struct {
	VersionID     string         `json:"version_id"`
	ContractID    string         `json:"contract_id"`
	TenantID      string         `json:"tenant_id"`
	VersionNumber int            `json:"version_number"`
	Status        ContractStatus `json:"status"`
	Title         string         `json:"title"`
	Description   string         `json:"description,omitempty"`
	EffectiveFrom string         `json:"effective_from"`
	EffectiveTo   *string        `json:"effective_to,omitempty"`
	ChangeSummary string         `json:"change_summary"`
	CreatedBy     string         `json:"created_by"`
	CreatedAt     time.Time      `json:"created_at"`
}

// --- Request / Response DTOs ---

type CreateContractRequest struct {
	LegalEntityID    string       `json:"legal_entity_id"`
	ContractType     ContractType `json:"contract_type"`
	Title            string       `json:"title"`
	Description      string       `json:"description,omitempty"`
	CounterpartyID   string       `json:"counterparty_id"`
	CounterpartyName string       `json:"counterparty_name"`
	EffectiveFrom    string       `json:"effective_from"`
	EffectiveTo      *string      `json:"effective_to,omitempty"`
	Currency         string       `json:"currency"`
	TotalValue       float64      `json:"total_value"`
	CreatedBy        string       `json:"created_by"`
	Jurisdiction      string `json:"jurisdiction,omitempty"`
	TemplateID        string `json:"template_id,omitempty"`
	AutoRenew         bool   `json:"auto_renew,omitempty"`
	RenewalNoticeDays *int   `json:"renewal_notice_days,omitempty"`
	// Separate jurisdiction facts (all optional; invalid shape -> 422). JurisdictionUnresolvedRef is an explicitly
	// unresolved raw reference, only allowed when no governing-law jurisdiction is given.
	ForumJurisdiction         string   `json:"forum_jurisdiction,omitempty"`
	IncorporationJurisdiction string   `json:"incorporation_jurisdiction,omitempty"`
	PerformanceLocation       string   `json:"performance_location,omitempty"`
	RegulatoryRegimes         []string `json:"regulatory_regimes,omitempty"`
	JurisdictionUnresolvedRef string   `json:"jurisdiction_unresolved_ref,omitempty"`
	// ImportedExecutedInstrument records a pre-existing, externally executed instrument as UNVERIFIED historical
	// evidence; ImportSourceReference (required with it) says where it came from.
	ImportedExecutedInstrument bool   `json:"imported_executed_instrument,omitempty"`
	ImportSourceReference      string `json:"import_source_reference,omitempty"`
	// ImportSourceSHA256 is the content hash of the vault version named by ImportSourceReference (required with it; ZS-LEG-DEC-055 L23).
	ImportSourceSHA256 string `json:"import_source_sha256,omitempty"`
	// ImportFile is a placeholder that is only ever REFUSED (422 import_file_upload_unsupported): file upload is deferred.
	ImportFile json.RawMessage `json:"import_file,omitempty"`
}

type UpdateContractRequest struct {
	Title            string  `json:"title,omitempty"`
	Description      string  `json:"description,omitempty"`
	CounterpartyName string  `json:"counterparty_name,omitempty"`
	EffectiveTo      *string `json:"effective_to,omitempty"`
	Currency         string  `json:"currency,omitempty"`
	TotalValue       float64 `json:"total_value,omitempty"`
	ChangeSummary    string  `json:"change_summary"`
	UpdatedBy        string  `json:"updated_by"`
	// Pointers so an explicit false / 0 is distinguishable from "not sent".
	Jurisdiction      string `json:"jurisdiction,omitempty"`
	TemplateID        string `json:"template_id,omitempty"`
	AutoRenew         *bool  `json:"auto_renew,omitempty"`
	RenewalNoticeDays *int   `json:"renewal_notice_days,omitempty"`
	ForumJurisdiction         string    `json:"forum_jurisdiction,omitempty"`
	IncorporationJurisdiction string    `json:"incorporation_jurisdiction,omitempty"`
	PerformanceLocation       string    `json:"performance_location,omitempty"`
	RegulatoryRegimes         *[]string `json:"regulatory_regimes,omitempty"`
	JurisdictionUnresolvedRef string    `json:"jurisdiction_unresolved_ref,omitempty"`
}

type SubmitReviewRequest struct {
	SubmittedBy string `json:"submitted_by"`
}

type ApproveContractRequest struct {
	ApprovedBy string `json:"approved_by"`
	// GovernanceDecisionID is required: the governance-decision-log-svc
	// decision that authorized this approval. Verified GRANTED before the
	// write proceeds — see handler.ApproveContract.
	GovernanceDecisionID string `json:"governance_decision_id"`
	// DocumentVaultID and DocumentHash optionally seal the final document at approval. When sealed, execution
	// must present the same digest or the approval is invalidated. DocumentHash requires DocumentVaultID.
	DocumentVaultID string `json:"document_vault_id,omitempty"`
	DocumentHash    string `json:"document_hash,omitempty"`
}

type SendForSignatureRequest struct {
	SentBy string `json:"sent_by"`
}

// RecordExecutionRequest carries the signing evidence produced once every
// required signature is in. LEG-08 (Electronic Signature Adapter) would
// normally be this service's source for SignatureStatus transitions; it
// does not exist anywhere in this repo yet, so execution is caller-asserted
// here — the same documented limitation pattern as board-resolutions-svc's
// voter roster.
type RecordExecutionRequest struct {
	// SignedBy is signing evidence: the signatory named on the instrument. It may
	// be someone outside the platform, such as a counterparty signatory.
	SignedBy string `json:"signed_by"`
	// SignatoryPrincipalID is the platform principal signing on this entity's
	// behalf. The execution gate checks that principal holds CONTRACT_SIGN and
	// any authority limit that covers the contract value; execution is refused
	// without it.
	SignatoryPrincipalID string  `json:"signatory_principal_id"`
	DocumentVaultID      *string `json:"document_vault_id,omitempty"`
	// DocumentHash is the sha256 hex of the executed document; it requires
	// DocumentVaultID.
	DocumentHash string `json:"document_hash,omitempty"`
}

type AmendContractRequest struct {
	AmendedBy        string  `json:"amended_by"`
	Title            string  `json:"title,omitempty"`
	Description      string  `json:"description,omitempty"`
	CounterpartyName string  `json:"counterparty_name,omitempty"`
	TotalValue       float64 `json:"total_value,omitempty"`
	ChangeSummary    string  `json:"change_summary"`
}

type RenewContractRequest struct {
	RenewedBy      string `json:"renewed_by"`
	NewEffectiveTo string `json:"new_effective_to"`
	ChangeSummary  string `json:"change_summary"`
}

type TerminateContractRequest struct {
	TerminatedBy    string `json:"terminated_by"`
	TerminationNote string `json:"termination_note"`
}
