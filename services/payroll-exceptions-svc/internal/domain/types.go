package domain

import "time"

type PayrollException struct {
	ExceptionID     string     `json:"exception_id"`
	TenantID        string     `json:"tenant_id"`
	PayrollRunID    string     `json:"payroll_run_id"`
	EmployeeID      *string    `json:"employee_id,omitempty"`
	ExceptionCode   string     `json:"exception_code"`
	Severity        string     `json:"severity"` // BLOCKER, CRITICAL, WARNING
	Description     string     `json:"description"`
	DetailsJSON     string     `json:"details_json"`
	Status          string     `json:"status"` // OPEN, IN_REVIEW, RESOLVED, WAIVED
	ResolutionNotes *string    `json:"resolution_notes,omitempty"`
	ResolvedBy      *string    `json:"resolved_by,omitempty"`
	ResolvedAt      *time.Time `json:"resolved_at,omitempty"`
	Assignee        *string    `json:"assignee,omitempty"`
	DueAt           *time.Time `json:"due_at,omitempty"`
	EvidenceRef     *string    `json:"evidence_ref,omitempty"`
	CorrelationID   string     `json:"correlation_id"`
	CreatedAt       time.Time  `json:"created_at"`
}

type RaiseExceptionRequest struct {
	PayrollRunID  string  `json:"payroll_run_id"`
	EmployeeID    *string `json:"employee_id,omitempty"`
	ExceptionCode string  `json:"exception_code"`
	Severity      string  `json:"severity"`
	Description   string  `json:"description"`
	DetailsJSON   string  `json:"details_json,omitempty"`
	CorrelationID string  `json:"correlation_id"`
	// Optional triage fields; see AssignExceptionRequest.
	Assignee string `json:"assignee,omitempty"`
	DueAt    string `json:"due_at,omitempty"` // YYYY-MM-DD or RFC 3339
}

type ResolveExceptionRequest struct {
	ResolutionNotes string `json:"resolution_notes"`
	Status          string `json:"status"` // RESOLVED or WAIVED
	// EvidenceRef points at the evidence behind the decision (a document or ticket reference).
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

// AssignExceptionRequest sets who owns an open exception and its deadline.
type AssignExceptionRequest struct {
	Assignee string `json:"assignee"`
	DueAt    string `json:"due_at,omitempty"` // YYYY-MM-DD or RFC 3339
}

type ReleaseBlockerSummary struct {
	PayrollRunID    string `json:"payroll_run_id"`
	TotalExceptions int    `json:"total_exceptions"`
	BlockerCount    int    `json:"blocker_count"`
	WarningCount    int    `json:"warning_count"`
	CanRelease      bool   `json:"can_release"`
}

type errorString string

func (e errorString) Error() string { return string(e) }

var (
	ErrExceptionNotFound       = errorString("payroll exception not found")
	ErrAlreadyResolved         = errorString("payroll exception already resolved or waived")
	ErrEmployeeNotFound        = errorString("employee not found or inactive")
	ErrAuthorizationDenied     = errorString("authorization denied for exception action")
	ErrAuthzServiceUnavailable = errorString("authorization-svc unavailable")
	ErrIdentityMissing         = errorString("caller identity missing")
	ErrStoreUnavailable        = errorString("payroll exceptions store unavailable")

	// ErrEmployeeValidationFailed means employee-master-svc could not be
	// reached to confirm the employee's real legal entity — fail closed
	// rather than proceeding with a placeholder entity that authorization
	// would evaluate meaninglessly.
	ErrEmployeeValidationFailed = errorString("failed to verify employee's legal entity: employee-master-svc unavailable")
)
