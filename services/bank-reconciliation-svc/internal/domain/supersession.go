package domain

import (
	"context"
	"time"
)

// BR-17h, CTO directive ZS-BNK05-CTO-001 D3 (proposed 2026-12-09; owner sign-off pending). A CERTIFIED run is
// corrected through a governed request: request, independent approval, period authorization, execution.

// SupersessionStatus is the lifecycle of a governed supersession request.
type SupersessionStatus string

const (
	SupersessionRequested SupersessionStatus = "REQUESTED"
	SupersessionApproved  SupersessionStatus = "APPROVED"
	SupersessionRejected  SupersessionStatus = "REJECTED"
	SupersessionCancelled SupersessionStatus = "CANCELLED"
	SupersessionExecuted  SupersessionStatus = "EXECUTED"
)

// SupersessionRequest is one governed request to amend a certified run. The prior run's certificate is kept exactly
// as issued; this record and its events are the audit trail of the amendment.
type SupersessionRequest struct {
	RequestID              string             `json:"request_id"`
	TenantID               string             `json:"tenant_id"`
	LegalEntityID          string             `json:"legal_entity_id"`
	RunID                  string             `json:"run_id"`
	OriginalCertifier      string             `json:"original_certifier"`
	RequestedBy            string             `json:"requested_by"`
	Reason                 string             `json:"reason"`
	Status                 SupersessionStatus `json:"status"`
	DecidedBy              *string            `json:"decided_by,omitempty"`
	DecidedAt              *time.Time         `json:"decided_at,omitempty"`
	DecisionNote           *string            `json:"decision_note,omitempty"`
	ApprovalExpiresAt      *time.Time         `json:"approval_expires_at,omitempty"`
	ExecutedBy             *string            `json:"executed_by,omitempty"`
	ExecutedAt             *time.Time         `json:"executed_at,omitempty"`
	SuccessorRunID         *string            `json:"successor_run_id,omitempty"`
	PeriodAuthorizationRef *string            `json:"period_authorization_ref,omitempty"`
	CorrelationID          string             `json:"correlation_id,omitempty"`
	// D3.1: the certificate being amended, as the service read it (never the caller's claim), whether the requester's expected
	// fingerprint (what they reviewed) matched it, and the evidence reference they gave. Nil/false before migration 000048.
	OldCertificateID            *string   `json:"old_certificate_id,omitempty"`
	OldFingerprint              *string   `json:"old_fingerprint,omitempty"`
	OldManifestSHA256           *string   `json:"old_manifest_sha256,omitempty"`
	ExpectedFingerprintVerified bool      `json:"expected_fingerprint_verified"`
	EvidenceID                  *string   `json:"evidence_id,omitempty"`
	Version                     int64     `json:"version"`
	CreatedAt                   time.Time `json:"created_at"`
	UpdatedAt                   time.Time `json:"updated_at"`
}

// CreateSupersessionRequest is the body of a request to amend a certified run.
type CreateSupersessionRequest struct {
	Reason string `json:"reason"`
	// ExpectedCertificateFingerprint is the protected fingerprint of the certificate the requester reviewed (from the
	// certificate manifest). Optional; when sent it must match the stored one (412), and the match is recorded. EvidenceID
	// references the late-data evidence the request rests on.
	ExpectedCertificateFingerprint string `json:"expected_certificate_fingerprint,omitempty"`
	EvidenceID                     string `json:"evidence_id,omitempty"`
}

type supersessionBasisKey struct{}

// SupersessionBasis is the expected old-certificate fingerprint and evidence reference a request carries to the store.
type SupersessionBasis struct{ ExpectedFingerprint, EvidenceID string }

func WithSupersessionBasis(ctx context.Context, b SupersessionBasis) context.Context {
	return context.WithValue(ctx, supersessionBasisKey{}, b)
}

func SupersessionBasisFrom(ctx context.Context) SupersessionBasis {
	b, _ := ctx.Value(supersessionBasisKey{}).(SupersessionBasis)
	return b
}

// DecideSupersessionRequest approves or rejects a request.
type DecideSupersessionRequest struct {
	Decision string `json:"decision"` // "APPROVE" | "REJECT"
	Note     string `json:"note"`
}

// ExecuteSupersessionResult is the outcome of an execution: the finished request and the successor DRAFT run.
type ExecuteSupersessionResult struct {
	Request      *SupersessionRequest `json:"request"`
	SuccessorRun *ReconciliationRun   `json:"successor_run"`
}

// PeriodAuthorization is the proof the close service authorized reperforming one run in its (possibly closed) period.
// The close service owns the grant (ACC-14): short-lived, single-use, scoped to tenant, entity, book, period, account,
// action, run and certificate, tied to the period revision. Reference is its identifier, stored on the request.
type PeriodAuthorization struct {
	Reference string
}

type periodAuthKey struct{}

// WithPeriodAuthorization carries the period authorization consumed for a governed successor's certification to the
// store, which records it and uses its presence as the backstop for the handler's requirement.
func WithPeriodAuthorization(ctx context.Context, a PeriodAuthorization) context.Context {
	return context.WithValue(ctx, periodAuthKey{}, a)
}

// PeriodAuthorizationFrom returns the period authorization the handler consumed, if any.
func PeriodAuthorizationFrom(ctx context.Context) (PeriodAuthorization, bool) {
	a, ok := ctx.Value(periodAuthKey{}).(PeriodAuthorization)
	return a, ok && a.Reference != ""
}

// PeriodAuthorizationScope is everything the grant must be scoped to.
type PeriodAuthorizationScope struct {
	TenantID      string
	LegalEntityID string
	BankAccountID string
	StatementDate string
	RunID         string
	RequestID     string
	// GrantID is the close service's reperform grant, issued by its period authority before execution.
	GrantID     string
	RequestedBy string
	ApprovedBy  string
}

// PeriodAuthorizer consumes the close service's reperform grant. Consume must be idempotent per RequestID (a retry
// of the same execution returns the same reference, never a second grant) and must fail closed: any error, including
// "close service unavailable" and "period revision changed", refuses the execution. A read-only status call is not
// an authorization and must never be wrapped as one.
type PeriodAuthorizer interface {
	Consume(ctx context.Context, scope PeriodAuthorizationScope) (PeriodAuthorization, error)
}

var (
	// ErrSupersedeRequiresGovernance: the plain reperform route refuses a CERTIFIED run once D3 is on.
	ErrSupersedeRequiresGovernance = errorString("a certified run is amended through a governed supersession request (request, independent approval, period authorization), not the plain reperform route")
	// ErrSuccessorCertificationNeedsGrant: a governed successor is certified only with a fresh period authorization
	// scoped to the successor run (CTO directive D3.2: recheck at successor certification).
	ErrSuccessorCertificationNeedsGrant = errorString("certifying a governed successor run needs a fresh period authorization (period_grant_id) issued by the close service for that run")
	// ErrSupersessionNotFound: no such request for this tenant.
	ErrSupersessionNotFound = errorString("supersession request not found")
	// ErrSupersessionOpen: the run already has an open request.
	ErrSupersessionOpen = errorString("the run already has an open supersession request")
	// ErrSupersessionNotCertified: only a CERTIFIED run is the subject of a governed supersession.
	ErrSupersessionNotCertified = errorString("only a CERTIFIED run can be superseded through a governed request")
	// ErrSupersessionSeparationOfDuties: requester, approver and original certifier must be pairwise different.
	ErrSupersessionSeparationOfDuties = errorString("the requester, the approver and the original certifier must be three different principals")
	// ErrSupersessionFingerprintMismatch: the fingerprint the requester says they reviewed is not the certificate's own (D3.1).
	ErrSupersessionFingerprintMismatch = errorString("the expected certificate fingerprint is not the fingerprint of the certificate being amended")
	// ErrSupersessionInvalidState: the request is not in a state that allows this step.
	ErrSupersessionInvalidState = errorString("the supersession request is not in a state that allows this step")
	// ErrSupersessionExpired: the approval's window has passed; request again.
	ErrSupersessionExpired = errorString("the supersession approval has expired; submit a new request")
	// ErrPeriodAuthorizationUnavailable: no period authorization could be obtained; fails closed.
	ErrPeriodAuthorizationUnavailable = errorString("period authorization for reperformance is unavailable; the supersession was not executed")
	// ErrPeriodAuthorizationDenied: the close service refused the grant.
	ErrPeriodAuthorizationDenied = errorString("the close service refused the period authorization for reperformance")
	// ErrSupersessionDisabled: the governed supersession feature is off.
	ErrSupersessionDisabled = errorString("governed supersession is not enabled")
	// ErrLegacyCompletionRunInUse: the account-day has a live reconciliation run, so the legacy completion would be a
	// second, uncontrolled certification of the same day (BR-17i, CTO directive D6.2).
	ErrLegacyCompletionRunInUse = errorString("this account and date are reconciled through a reconciliation run; certify the run instead of completing the statement")
	// ErrLegacyCompletionDisabled: the legacy completion route is switched off.
	ErrLegacyCompletionDisabled = errorString("legacy statement completion is disabled; use the reconciliation run workflow (create, freeze, match, certify)")
)

// ReviewRequirement (CTO directive D3.4) marks a later run that relied on a superseded run's reconciling items: its
// certification must be reviewed (and the account's close stays blocked) until an independent principal resolves it.
type ReviewRequirement struct {
	RequirementID     string     `json:"requirement_id"`
	TenantID          string     `json:"tenant_id"`
	LegalEntityID     string     `json:"legal_entity_id"`
	BankAccountID     string     `json:"bank_account_id"`
	RunID             string     `json:"run_id"`
	CausedByRequestID string     `json:"caused_by_request_id"`
	CausedByRunID     string     `json:"caused_by_run_id"`
	Reason            string     `json:"reason"`
	Status            string     `json:"status"`
	ResolvedBy        *string    `json:"resolved_by,omitempty"`
	ResolvedAt        *time.Time `json:"resolved_at,omitempty"`
	ResolutionNote    *string    `json:"resolution_note,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
}

var (
	// ErrReviewRequirementNotFound: no such requirement for this run.
	ErrReviewRequirementNotFound = errorString("review requirement not found")
	// ErrReviewRequirementResolved: the requirement is already resolved.
	ErrReviewRequirementResolved = errorString("the review requirement is already resolved")
	// ErrReviewResolverNotIndependent: the resolver must differ from the request's requester and executor.
	ErrReviewResolverNotIndependent = errorString("the resolver must differ from the supersession request's requester and executor")
	// ErrReviewNoteRequired: a resolution states what was reviewed.
	ErrReviewNoteRequired = errorString("a resolution note stating what was reviewed is required")
)
