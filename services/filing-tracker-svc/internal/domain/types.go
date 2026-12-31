package domain

import (
	"errors"
	"time"
)

var (
	ErrRequirementNotFound = errors.New("filing requirement not found")
	ErrAlreadySubmitted    = errors.New("filing requirement is already submitted")
	ErrAlreadyConfirmed    = errors.New("filing requirement is already confirmed")
	ErrAlreadyOverdue      = errors.New("filing requirement is already marked overdue")

	// ErrNotSubmitted is a confirm of a filing that was never submitted.
	ErrNotSubmitted = errors.New("only a SUBMITTED filing requirement can be confirmed")

	// ErrDuplicateRequirement is a second requirement for the same entity,
	// jurisdiction, filing type and period (uk_filing_req_period).
	ErrDuplicateRequirement = errors.New("filing requirement for this entity, jurisdiction, filing type and period already exists")

	// ErrTenantMissing means the request carried no X-Tenant-Id. It is an
	// unauthenticated request, not an empty tenant named "default".
	ErrTenantMissing = errors.New("tenant scope missing")

	// ErrSegregationOfDuties is a confirm by the principal who submitted the
	// filing: submit and confirm must be done by different principals.
	ErrSegregationOfDuties = errors.New("the principal who submitted the filing may not confirm it")

	// ErrActorRequired is a write that reached the store without the
	// gateway-verified principal that performs it.
	ErrActorRequired = errors.New("acting principal is required")

	// ErrNotSubmittedForRejection is a rejection of a filing that was never
	// submitted: only the authority's answer to a submission can reject it.
	ErrNotSubmittedForRejection = errors.New("only a SUBMITTED filing requirement can be recorded as rejected")
)

// SourceTypePayrollRun names a payroll run (payroll-run-svc run id) as the
// object a filing reports on.
const SourceTypePayrollRun = "PAYROLL_RUN"

type FilingStatus string

const (
	StatusScheduled  FilingStatus = "SCHEDULED"
	StatusDraftReady FilingStatus = "DRAFT_READY"
	StatusSubmitted  FilingStatus = "SUBMITTED"
	StatusConfirmed  FilingStatus = "CONFIRMED"
	StatusOverdue    FilingStatus = "OVERDUE"
	StatusRejected   FilingStatus = "REJECTED"
)

// FilingRequirement represents a scheduled or active statutory filing requirement tracked by authority.
type FilingRequirement struct {
	FilingID              string       `json:"filing_id"`
	TenantID              string       `json:"tenant_id"`
	LegalEntityID         string       `json:"legal_entity_id"`
	JurisdictionID        string       `json:"jurisdiction_id"`
	FilingAuthority       string       `json:"filing_authority"`
	FilingType            string       `json:"filing_type"`
	PeriodKey             string       `json:"period_key"`
	DueDate               string       `json:"due_date"`
	Status                FilingStatus `json:"status"`
	SubmissionReference   *string      `json:"submission_reference,omitempty"`
	SubmittedAt           *time.Time   `json:"submitted_at,omitempty"`
	SubmittedBy           *string      `json:"submitted_by,omitempty"`
	ConfirmationReference *string      `json:"confirmation_reference,omitempty"`
	ConfirmedAt           *time.Time   `json:"confirmed_at,omitempty"`
	RejectionReason       string       `json:"rejection_reason,omitempty"`
	Notes                 string       `json:"notes,omitempty"`
	CreatedBy             string       `json:"created_by"`
	CreatedAt             time.Time    `json:"created_at"`
	UpdatedAt             time.Time    `json:"updated_at"`
	// RowVersion is raised by one on every change; see Permit.RowVersion.
	RowVersion int64 `json:"row_version"`

	// SourceType and SourceRef name the business object the filing reports
	// on (PAYROLL_RUN + run id). Both or neither.
	SourceType              *string    `json:"source_type,omitempty"`
	SourceRef               *string    `json:"source_ref,omitempty"`
	SubmissionEvidenceRef   *string    `json:"submission_evidence_ref,omitempty"`
	ConfirmedBy             *string    `json:"confirmed_by,omitempty"`
	ConfirmationEvidenceRef *string    `json:"confirmation_evidence_ref,omitempty"`
	RejectedAt              *time.Time `json:"rejected_at,omitempty"`
	RejectedBy              *string    `json:"rejected_by,omitempty"`
	RejectionEvidenceRef    *string    `json:"rejection_evidence_ref,omitempty"`

	// Overdue is derived at read time (spec: an overdue flag must not
	// overwrite the business status): due date passed and the filing was
	// neither sent nor acknowledged. Not stored.
	Overdue bool `json:"overdue"`
}

// ListFilter narrows a requirement list. Empty fields do not filter.
type ListFilter struct {
	LegalEntityID   string
	JurisdictionID  string
	FilingAuthority string
	Status          string
	SourceType      string
	SourceRef       string
}

// FlagOverdue sets the derived Overdue flag for today (YYYY-MM-DD).
func (f *FilingRequirement) FlagOverdue(todayStr string) {
	switch f.Status {
	case StatusSubmitted, StatusConfirmed:
		f.Overdue = false
	default:
		f.Overdue = f.DueDate != "" && todayStr > f.DueDate
	}
}

// CreateRequirementRequest is the payload to schedule a new filing requirement.
type CreateRequirementRequest struct {
	LegalEntityID   string `json:"legal_entity_id"`
	JurisdictionID  string `json:"jurisdiction_id"`
	FilingAuthority string `json:"filing_authority"`
	FilingType      string `json:"filing_type"`
	PeriodKey       string `json:"period_key"`
	DueDate         string `json:"due_date"`
	Notes           string `json:"notes,omitempty"`
	CreatedBy       string `json:"created_by"`
	SourceType      string `json:"source_type,omitempty"`
	SourceRef       string `json:"source_ref,omitempty"`
}

// SubmitFilingRequest is the payload to record authority submission.
type SubmitFilingRequest struct {
	SubmissionReference string `json:"submission_reference"`
	SubmittedBy         string `json:"submitted_by"`
	Notes               string `json:"notes,omitempty"`
	EvidenceRef         string `json:"evidence_ref,omitempty"`
}

// ConfirmFilingRequest is the payload to record authority confirmation.
type ConfirmFilingRequest struct {
	ConfirmationReference string `json:"confirmation_reference"`
	Notes                 string `json:"notes,omitempty"`
	EvidenceRef           string `json:"evidence_ref,omitempty"`
}

// RejectFilingRequest records that the authority rejected a submission.
type RejectFilingRequest struct {
	RejectionReason string `json:"rejection_reason"`
	EvidenceRef     string `json:"evidence_ref,omitempty"`
	Notes           string `json:"notes,omitempty"`
}

// CheckOverdue checks if the filing requirement is past its due date.
func (f *FilingRequirement) CheckOverdue(todayStr string) bool {
	if f.Status == StatusSubmitted || f.Status == StatusConfirmed {
		return false
	}
	if todayStr > f.DueDate {
		f.Status = StatusOverdue
		return true
	}
	return false
}
