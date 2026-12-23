package domain

import (
	"fmt"
	"strings"
	"time"
)

// Restricted cash (tracker TR-09, treasury A14; CTO directive ZS-FIN-CTO-002
// T12). BNK-01 owns the account's restrictions as governed records: every
// change is a request that a second person approves. See migration 000027.

// Restriction request actions.
const (
	RestrictionActionRestrict = "RESTRICT" // restrict an amount, or (with a target) supersede an earlier restriction
	RestrictionActionRelease  = "RELEASE"  // end a restriction or an attestation
	RestrictionActionAttest   = "ATTEST"   // certify the account's restrictions are completely recorded
)

// Restriction request statuses.
const (
	RestrictionRequestPending  = "PENDING_APPROVAL"
	RestrictionRequestApproved = "APPROVED"
	RestrictionRequestRejected = "REJECTED"
)

// Restriction status of an account at a point in time.
const (
	RestrictionStatusKnown   = "KNOWN"   // an approved, unreleased attestation is in force
	RestrictionStatusUnknown = "UNKNOWN" // none is: the account's restrictions are not known, never assumed zero
)

// RestrictionTypes are the kinds of restriction a RESTRICT records. A fixed
// list so a report can group them; OTHER needs the reason to say what it is.
var RestrictionTypes = map[string]bool{
	"PLEDGE": true, "ESCROW": true, "LEGAL_HOLD": true, "REGULATORY": true,
	"COLLATERAL": true, "MINIMUM_BALANCE_COVENANT": true, "OTHER": true,
}

// RestrictionRequest is one request in an account's restriction register.
type RestrictionRequest struct {
	RequestID       string  `json:"request_id"`
	TenantID        string  `json:"tenant_id"`
	LegalEntityID   string  `json:"legal_entity_id"`
	BankAccountID   string  `json:"bank_account_id"`
	Action          string  `json:"action"`
	TargetRequestID string  `json:"target_request_id,omitempty"`
	RestrictionType string  `json:"restriction_type,omitempty"`
	CurrencyCode    string  `json:"currency_code,omitempty"`
	Amount          Decimal `json:"amount,omitempty"`
	// ExcludedByBank: the bank already leaves this amount out of the
	// account's available balance (a bank hold), so it is not deducted a
	// second time.
	ExcludedByBank *bool      `json:"excluded_by_bank,omitempty"`
	EffectiveFrom  string     `json:"effective_from"` // YYYY-MM-DD
	EffectiveTo    string     `json:"effective_to,omitempty"`
	EvidenceRef    string     `json:"evidence_ref"`
	Reason         string     `json:"reason"`
	Status         string     `json:"status"`
	ProposedBy     string     `json:"proposed_by_principal_id"`
	ProposedAt     time.Time  `json:"proposed_at"`
	DecidedBy      string     `json:"decided_by_principal_id,omitempty"`
	DecidedAt      *time.Time `json:"decided_at,omitempty"`
	DecisionReason string     `json:"decision_reason,omitempty"`
}

// ProposeRestrictionParams is a new request. RequestKey is the client's
// Idempotency-Key and RequestHash the hash of what it asked for.
type ProposeRestrictionParams struct {
	TenantID, BankAccountID, ProposedBy string
	Action, TargetRequestID             string
	RestrictionType, CurrencyCode       string
	Amount                              Decimal
	ExcludedByBank                      *bool
	EffectiveFrom, EffectiveTo          string
	EvidenceRef, Reason                 string
	RequestKey, RequestHash             string
}

// DecideRestrictionParams approves or rejects a pending request.
type DecideRestrictionParams struct {
	TenantID, BankAccountID, RequestID, DeciderID, Reason string
	Approve                                               bool
}

// AccountRestrictions is an account's register and what it means now.
type AccountRestrictions struct {
	BankAccountID string `json:"bank_account_id"`
	Status        string `json:"restriction_status"`
	// RestrictedAmount is what liquidity deducts now: approved and pending
	// restrictions in force, except those the bank already excludes.
	RestrictedAmount Decimal              `json:"restricted_amount"`
	Requests         []RestrictionRequest `json:"requests"`
}

// EntityRestrictions is the restriction side of an entity's cash in one
// currency: the deductible sum over its active accounts, and the accounts
// whose restrictions are unknown.
type EntityRestrictions struct {
	RestrictedAmount Decimal
	UnknownAccounts  []string
}

// ValidateRestrictionProposal checks what can be checked without the
// database. The account's currency, the target and the effective dates
// against the target are checked by the store.
func ValidateRestrictionProposal(p *ProposeRestrictionParams) error {
	p.Action = strings.ToUpper(strings.TrimSpace(p.Action))
	p.RestrictionType = strings.ToUpper(strings.TrimSpace(p.RestrictionType))
	p.CurrencyCode = strings.ToUpper(strings.TrimSpace(p.CurrencyCode))
	p.EvidenceRef = strings.TrimSpace(p.EvidenceRef)
	p.Reason = strings.TrimSpace(p.Reason)
	p.TargetRequestID = strings.TrimSpace(p.TargetRequestID)
	if p.EvidenceRef == "" || p.Reason == "" {
		return restrictionInvalid("evidence_ref and reason are required")
	}
	from, err := time.Parse("2006-01-02", p.EffectiveFrom)
	if err != nil {
		return restrictionInvalid("effective_from must be a date (YYYY-MM-DD)")
	}
	switch p.Action {
	case RestrictionActionRestrict:
		if !RestrictionTypes[p.RestrictionType] {
			return restrictionInvalid("restriction_type is not one of the known types")
		}
		if p.CurrencyCode == "" || p.ExcludedByBank == nil {
			return restrictionInvalid("a restriction needs currency_code and excluded_by_bank")
		}
		if _, err := ValidatePositiveMoney(p.Amount); err != nil {
			return restrictionInvalid("amount: " + err.Error())
		}
		if p.EffectiveTo != "" {
			to, err := time.Parse("2006-01-02", p.EffectiveTo)
			if err != nil || to.Before(from) {
				return restrictionInvalid("effective_to must be a date on or after effective_from")
			}
		}
	case RestrictionActionRelease, RestrictionActionAttest:
		if p.RestrictionType != "" || p.CurrencyCode != "" || p.Amount != "" || p.ExcludedByBank != nil || p.EffectiveTo != "" {
			return restrictionInvalid(p.Action + " carries no type, currency, amount, excluded_by_bank or effective_to")
		}
		if p.Action == RestrictionActionRelease && p.TargetRequestID == "" {
			return restrictionInvalid("a release names the request it ends (target_request_id)")
		}
		if p.Action == RestrictionActionAttest && p.TargetRequestID != "" {
			return restrictionInvalid("an attestation has no target")
		}
	default:
		return restrictionInvalid("action must be RESTRICT, RELEASE or ATTEST")
	}
	return nil
}

// Restriction errors.
const (
	ErrRestrictionInvalid = errorString("the restriction request is invalid")
	// ErrRestrictionsUnknown: no approved attestation is in force for the
	// account, so what of its cash is restricted is not known. It cannot
	// fund a commitment (directive T12: "If restrictions are unknown, the
	// affected account is ineligible for commitments").
	ErrRestrictionsUnknown          = errorString("the account's restricted cash is not known: no approved restriction attestation is in force")
	ErrRestrictionRequestNotFound   = errorString("restriction request not found")
	ErrRestrictionRequestNotPending = errorString("restriction request is already decided")
	ErrRestrictionTargetInvalid     = errorString("the request's target cannot be released or superseded")
	ErrRestrictionChangePending     = errorString("another change to the target is already pending or approved")
	ErrRestrictionDuplicate         = errorString("this restriction is already recorded")
	ErrRestrictionSelfApproval      = errorString("a restriction request cannot be decided by its proposer")
	ErrRestrictionKeyReused         = errorString("the Idempotency-Key was used for another restriction request")
	ErrRestrictionReasonRequired    = errorString("a rejection needs a reason")
)

func restrictionInvalid(detail string) error {
	return fmt.Errorf("%w: %s", ErrRestrictionInvalid, detail)
}
