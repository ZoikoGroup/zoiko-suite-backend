package domain

import "time"

// ACC-14 period reperform grant, for BNK-05 BR-17h (CTO directive ZS-BNK05-CTO-001 D3, owner sign-off pending). A
// short-lived, single-use authorization to supersede and reperform one certified bank reconciliation run in a period
// that currently accepts ordinary activity. It is bound to the period's revision at issue.

// ReperformGrantAction is the only action a grant can authorize.
const ReperformGrantAction = "BANKREC_RUN_REPERFORM"

// Grant lifecycle.
const (
	GrantIssued   = "ISSUED"
	GrantConsumed = "CONSUMED"
	GrantRevoked  = "REVOKED"
)

// Grant limits: short-lived by design.
const (
	DefaultReperformGrantTTL = 15 * time.Minute
	MaxReperformGrantTTL     = time.Hour
)

// ReperformGrant is one grant. PeriodRevision is the number of state transitions the period had at issue.
type ReperformGrant struct {
	GrantID          string     `json:"grant_id"`
	TenantID         string     `json:"tenant_id"`
	LegalEntityID    string     `json:"legal_entity_id"`
	FiscalPeriodID   string     `json:"fiscal_period_id"`
	Action           string     `json:"action"`
	BankAccountID    string     `json:"bank_account_id"`
	RunID            string     `json:"run_id"`
	PeriodRevision   int64      `json:"period_revision"`
	Reason           string     `json:"reason"`
	IssuedBy         string     `json:"issued_by"`
	IssuedAt         time.Time  `json:"issued_at"`
	ExpiresAt        time.Time  `json:"expires_at"`
	Status           string     `json:"status"`
	ConsumedBy       *string    `json:"consumed_by,omitempty"`
	ConsumedAt       *time.Time `json:"consumed_at,omitempty"`
	ConsumeRequestID *string    `json:"consume_request_id,omitempty"`
	RevokedBy        *string    `json:"revoked_by,omitempty"`
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
	RevokeReason     *string    `json:"revoke_reason,omitempty"`
}

// IssueReperformGrantRequest is the body of an issue: the run the grant is for and how long it lives.
type IssueReperformGrantRequest struct {
	BankAccountID string `json:"bank_account_id"`
	RunID         string `json:"run_id"`
	Reason        string `json:"reason"`
	TTLSeconds    int    `json:"ttl_seconds"`
}

// ConsumeReperformGrantRequest is the consumer's scope echo. RequestID is the consumer's own idempotency identity (the
// supersession request): the same RequestID consumes the grant once and answers the same way ever after.
type ConsumeReperformGrantRequest struct {
	RequestID     string `json:"request_id"`
	LegalEntityID string `json:"legal_entity_id"`
	BankAccountID string `json:"bank_account_id"`
	RunID         string `json:"run_id"`
	Action        string `json:"action"`
	// RequestedBy and ApprovedBy are the principals of the amendment; the grant's issuer must be neither.
	RequestedBy string `json:"requested_by"`
	ApprovedBy  string `json:"approved_by"`
}

// ReperformGrantConsumption is the answer to a consume: Reference is what the consumer stores as its period
// authorization reference.
type ReperformGrantConsumption struct {
	Reference      string    `json:"reference"`
	GrantID        string    `json:"grant_id"`
	FiscalPeriodID string    `json:"fiscal_period_id"`
	PeriodRevision int64     `json:"period_revision"`
	ConsumedAt     time.Time `json:"consumed_at"`
	Replayed       bool      `json:"replayed"`
}

var (
	ErrGrantNotFound             = errorString("reperform grant not found")
	ErrGrantAlreadyIssued        = errorString("this run already has a live reperform grant; revoke it or let it expire")
	ErrGrantNotIssuable          = errorString("the period does not currently accept ordinary activity (it is closed, in review or its reopen window ended); reopen it through an approved reopen request first")
	ErrGrantExpired              = errorString("the reperform grant has expired")
	ErrGrantConsumed             = errorString("the reperform grant was already consumed by another request")
	ErrGrantRevoked              = errorString("the reperform grant was revoked")
	ErrGrantScopeMismatch        = errorString("the reperform grant is not for this legal entity, bank account, run or action")
	ErrGrantPeriodChanged        = errorString("the period changed state since the grant was issued; request a new grant")
	ErrGrantIssuerNotIndependent = errorString("the grant's issuer must be neither the requester nor the approver of the amendment")
	ErrGrantTTLInvalid           = errorString("ttl_seconds must be between 1 and 3600")
)
