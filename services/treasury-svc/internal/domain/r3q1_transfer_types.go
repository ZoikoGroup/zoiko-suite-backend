package domain

// CTO directive ZS-FIN-CTO-003 Q1/Q2 (tracker TR-15b): a treasury transfer carries a governed, fixed reference type,
// enabled per tenant and legal entity in a versioned treasury type register, OFF until enabled.
//
// Q1: "All five types default OFF for every tenant/entity/route. Treasury owns a versioned treasury-svc type register
// ... Enable SWEEP first and INTERCOMPANY_FUNDING only with evidence of authority, route capability, limits, account
// entitlement, accounting mappings and legal/tax clearance ... Pooling, deposit and debt remain disabled. Existing untyped
// drafts must be reclassified and reapproved." Acceptance: "Missing or inactive configuration rejects approval/execute;
// policy revoked after approval blocks execution. No generic type or tenant-global fallback."
// Q2: "SWEEP requires distinct accounts of the same legal entity. INTERCOMPANY_FUNDING requires distinct authorized
// entities ... and both entities' books."

import (
	"fmt"
	"strings"
	"time"
)

// The governed transfer types.
const (
	TransferTypeSweep              = "SWEEP"
	TransferTypeIntercompanyFund   = "INTERCOMPANY_FUNDING"
	TransferTypePooling            = "POOLING"
	TransferTypeDepositPlacement   = "DEPOSIT_PLACEMENT"
	TransferTypeDebtRepayment      = "DEBT_REPAYMENT"
	TypeEnablementPending          = "PENDING_APPROVAL"
	TypeEnablementActive           = "ACTIVE"
	TypeEnablementRejected         = "REJECTED"
	TypeEnablementRevoked          = "REVOKED"
	maxTypeEnablementEvidenceRunes = 1000
)

// KnownTransferType: one of the five governed types.
func KnownTransferType(t string) bool {
	switch t {
	case TransferTypeSweep, TransferTypeIntercompanyFund, TransferTypePooling, TransferTypeDepositPlacement, TransferTypeDebtRepayment:
		return true
	}
	return false
}

// EnableableTransferType: the types that may be enabled at all. Pooling, deposit placement and debt repayment "remain
// disabled" until separate controls and contracts are approved.
func EnableableTransferType(t string) bool {
	return t == TransferTypeSweep || t == TransferTypeIntercompanyFund
}

var (
	ErrTransferTypeInvalid         = errorString("transfer_type must be SWEEP, INTERCOMPANY_FUNDING, POOLING, DEPOSIT_PLACEMENT or DEBT_REPAYMENT")
	ErrTransferTypeDisabled        = errorString("this transfer type is disabled; only SWEEP and INTERCOMPANY_FUNDING can be enabled")
	ErrTransferTypeAccountMismatch = errorString("the transfer type does not fit the accounts")
	ErrTransferTypeNotEnabled      = errorString("the transfer type is not enabled for the legal entity")
	ErrTypeEnablementNotFound      = errorString("transfer type enablement not found")
	ErrTypeEnablementNotPending    = errorString("the transfer type enablement is already decided")
	ErrTypeEnablementNotActive     = errorString("the transfer type enablement is not active")
	ErrTypeEnablementSelfApproval  = errorString("a transfer type enablement is approved by someone other than its proposer")
	ErrTypeEnablementPending       = errorString("a change to this transfer type's enablement is already pending")
	ErrTypeEnablementInvalid       = errorString("invalid transfer type enablement")
	// ErrExecutorNotIndependent (Q3): the person who releases a transfer is none of its maker, approver or authorizer.
	ErrExecutorNotIndependent = errorString("a transfer is released by someone other than its maker, approver and authorizer")
)

// ExecutorIndependent reports whether principal may release t (Q3 three-person separation, rechecked at release).
func ExecutorIndependent(t *TreasuryTransfer, principal string) bool {
	return principal != "" && principal != t.MakerPrincipalID && principal != t.CheckerPrincipalID && principal != t.AuthorizerPrincipalID
}

// ValidateTransferTypeForAccounts is Q2's account rule, checked at approval and again at release.
func ValidateTransferTypeForAccounts(transferType string, crossEntity bool) error {
	switch {
	case transferType == "":
		return ErrTransferTypeRequired
	case !KnownTransferType(transferType):
		return ErrTransferTypeInvalid
	case !EnableableTransferType(transferType):
		return fmt.Errorf("%w: %s", ErrTransferTypeDisabled, transferType)
	case transferType == TransferTypeSweep && crossEntity:
		return fmt.Errorf("%w: a SWEEP moves cash between accounts of one legal entity", ErrTransferTypeAccountMismatch)
	case transferType == TransferTypeIntercompanyFund && !crossEntity:
		return fmt.Errorf("%w: INTERCOMPANY_FUNDING moves cash between two legal entities", ErrTransferTypeAccountMismatch)
	}
	return nil
}

// TransferTypeEnablement is one version of a legal entity's enablement of a transfer type.
type TransferTypeEnablement struct {
	EnablementID  string     `json:"enablement_id"`
	TenantID      string     `json:"tenant_id"`
	LegalEntityID string     `json:"legal_entity_id"`
	TransferType  string     `json:"transfer_type"`
	Version       int        `json:"version"`
	Status        string     `json:"status"`
	EvidenceRef   string     `json:"evidence_ref"`
	Reason        string     `json:"reason"`
	ProposedBy    string     `json:"proposed_by"`
	DecidedBy     *string    `json:"decided_by,omitempty"`
	DecidedAt     *time.Time `json:"decided_at,omitempty"`
	DecisionNote  string     `json:"decision_note,omitempty"`
	RevokedBy     *string    `json:"revoked_by,omitempty"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
	RevokeReason  string     `json:"revoke_reason,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

// ProposeTypeEnablementParams proposes enabling a type for a legal entity. EvidenceRef names the evidence Q1 requires
// (authority, route capability, limits, account entitlement, accounting mappings, legal/tax clearance).
type ProposeTypeEnablementParams struct {
	TenantID, LegalEntityID, TransferType, EvidenceRef, Reason, ProposedBy string
	RequestKey                                                             string // Idempotency-Key
}

// Validate normalises and checks a proposal.
func (p ProposeTypeEnablementParams) Validate() (ProposeTypeEnablementParams, error) {
	p.TransferType = strings.ToUpper(strings.TrimSpace(p.TransferType))
	p.EvidenceRef, p.Reason, p.LegalEntityID = strings.TrimSpace(p.EvidenceRef), strings.TrimSpace(p.Reason), strings.TrimSpace(p.LegalEntityID)
	switch {
	case !KnownTransferType(p.TransferType):
		return p, ErrTransferTypeInvalid
	case !EnableableTransferType(p.TransferType):
		return p, fmt.Errorf("%w: %s", ErrTransferTypeDisabled, p.TransferType)
	case p.LegalEntityID == "":
		return p, fmt.Errorf("%w: legal_entity_id is required", ErrTypeEnablementInvalid)
	case p.EvidenceRef == "" || p.Reason == "":
		return p, fmt.Errorf("%w: evidence_ref and reason are required", ErrTypeEnablementInvalid)
	case len([]rune(p.EvidenceRef)) > maxTypeEnablementEvidenceRunes || len([]rune(p.Reason)) > maxTypeEnablementEvidenceRunes:
		return p, fmt.Errorf("%w: evidence_ref and reason are at most %d characters", ErrTypeEnablementInvalid, maxTypeEnablementEvidenceRunes)
	case strings.TrimSpace(p.RequestKey) == "":
		return p, fmt.Errorf("%w: Idempotency-Key is required", ErrTypeEnablementInvalid)
	}
	return p, nil
}

// DecideTypeEnablementParams approves or rejects a pending enablement, by someone other than its proposer.
type DecideTypeEnablementParams struct {
	TenantID, EnablementID, DeciderID, Note string
	Approve                                 bool
}

// RevokeTypeEnablementParams ends an active enablement. Transfers approved under it can no longer be released.
type RevokeTypeEnablementParams struct {
	TenantID, EnablementID, RevokedBy, Reason string
}
