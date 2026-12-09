package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Variation errors.
var (
	ErrVariationNotFound = errors.New("variation not found")

	// ErrVariationNotDecidable: the variation is not in a status the requested
	// action can act on (approve and reject need PROPOSED; withdraw needs
	// PROPOSED; apply needs APPROVED).
	ErrVariationNotDecidable = errors.New("variation is not in a status this action can act on")

	// ErrVariationSelfDecision enforces segregation of duties: the principal who
	// proposed a variation may not approve or reject it.
	ErrVariationSelfDecision = errors.New("principal may not approve or reject a variation they proposed")

	// ErrVariationWithdrawNotProposer: only the proposer may withdraw.
	ErrVariationWithdrawNotProposer = errors.New("only the principal who proposed a variation may withdraw it")

	// ErrVariationContractStatus: variations apply to EFFECTIVE contracts only,
	// the same status the amend route requires.
	ErrVariationContractStatus = errors.New("variations can only be proposed against, and applied to, an EFFECTIVE contract")

	// ErrVariationStale: the contract changed after the variation was proposed,
	// so what was approved no longer describes what would be written.
	ErrVariationStale = errors.New("the contract has changed since this variation was proposed")

	// ErrVariationEmpty: a variation must change at least one term.
	ErrVariationEmpty = errors.New("a variation must propose at least one change: title, description, counterparty_name or total_value")

	// ErrDirectAmendRefused: this deployment requires changes to an effective
	// contract to go through an approved variation.
	ErrDirectAmendRefused = errors.New("direct amendment is disabled: propose a variation, have it approved by someone else, then apply it")
)

// VariationStatus is the lifecycle of one variation.
type VariationStatus string

const (
	VariationStatusProposed  VariationStatus = "PROPOSED"
	VariationStatusApproved  VariationStatus = "APPROVED"
	VariationStatusRejected  VariationStatus = "REJECTED"
	VariationStatusWithdrawn VariationStatus = "WITHDRAWN"
	VariationStatusApplied   VariationStatus = "APPLIED"
)

// VariationDecision is what a principal does to a proposed variation.
type VariationDecision string

const (
	VariationDecisionApprove  VariationDecision = "APPROVE"
	VariationDecisionReject   VariationDecision = "REJECT"
	VariationDecisionWithdraw VariationDecision = "WITHDRAW"
)

// Variation is a proposed change to an effective contract. Requested, approved
// and applied are three separate facts: approval changes nothing, and only
// applying writes to the contract.
type Variation struct {
	VariationID   string `json:"variation_id"`
	ContractID    string `json:"contract_id"`
	TenantID      string `json:"tenant_id"`
	LegalEntityID string `json:"legal_entity_id"`
	Reason        string `json:"reason"`
	// BaseVersion is the contract version the proposal was written against.
	BaseVersion int `json:"base_version"`

	ProposedTitle        *string  `json:"proposed_title,omitempty"`
	ProposedDescription  *string  `json:"proposed_description,omitempty"`
	ProposedCounterparty *string  `json:"proposed_counterparty_name,omitempty"`
	ProposedTotalValue   *float64 `json:"proposed_total_value,omitempty"`
	// PatchHash digests the proposed values, so what was approved can be compared
	// with what was applied.
	PatchHash string `json:"patch_hash"`

	Status     VariationStatus `json:"status"`
	ProposedBy string          `json:"proposed_by"`
	ProposedAt time.Time       `json:"proposed_at"`

	DecidedBy    *string    `json:"decided_by,omitempty"`
	DecidedAt    *time.Time `json:"decided_at,omitempty"`
	DecisionNote *string    `json:"decision_note,omitempty"`

	AppliedBy              *string    `json:"applied_by,omitempty"`
	AppliedAt              *time.Time `json:"applied_at,omitempty"`
	AppliedContractVersion *int       `json:"applied_contract_version,omitempty"`
}

// ProposeVariationRequest is the body of POST /v1/contracts/{id}/variations.
type ProposeVariationRequest struct {
	ProposedBy           string   `json:"proposed_by"`
	Reason               string   `json:"reason"`
	Title                *string  `json:"title,omitempty"`
	Description          *string  `json:"description,omitempty"`
	CounterpartyName     *string  `json:"counterparty_name,omitempty"`
	TotalValue           *float64 `json:"total_value,omitempty"`
	ExpectedContractVers *int     `json:"expected_contract_version,omitempty"`
}

// DecideVariationRequest is the body of approve, reject and withdraw.
type DecideVariationRequest struct {
	Note      string `json:"note"`
	DecidedBy string `json:"decided_by"`
}

// Validate checks the request and trims the text fields. It never changes what
// the caller meant: blank strings are treated as "not proposed".
func (r *ProposeVariationRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	norm := func(s *string) *string {
		if s == nil {
			return nil
		}
		t := strings.TrimSpace(*s)
		if t == "" {
			return nil
		}
		return &t
	}
	r.Title, r.Description, r.CounterpartyName = norm(r.Title), norm(r.Description), norm(r.CounterpartyName)
	if r.TotalValue != nil && *r.TotalValue <= 0 {
		return errors.New("total_value must be greater than zero")
	}
	if r.Title == nil && r.Description == nil && r.CounterpartyName == nil && r.TotalValue == nil {
		return ErrVariationEmpty
	}
	return nil
}

// HashPatch digests the proposed values in a fixed order, so the same proposal
// always yields the same hash.
func HashPatch(title, description, counterparty *string, totalValue *float64) string {
	part := func(label string, s *string) string {
		if s == nil {
			return label + "=<unchanged>"
		}
		return fmt.Sprintf("%s=%q", label, *s)
	}
	tv := "total_value=<unchanged>"
	if totalValue != nil {
		tv = fmt.Sprintf("total_value=%.2f", *totalValue)
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		part("title", title), part("description", description), part("counterparty_name", counterparty), tv,
	}, "\n")))
	return hex.EncodeToString(sum[:])
}

// VariationSummary is a contract's variation position for the commercial register.
type VariationSummary struct {
	// Proposed is variations awaiting a decision; Approved is approved and not
	// yet applied. Both are counts of what exists, not of what is overdue.
	Proposed int `json:"proposed"`
	Approved int `json:"approved_awaiting_application"`
	// LatestStatus is the status of the most recently proposed variation, empty
	// when none was ever proposed.
	LatestStatus VariationStatus `json:"latest_status,omitempty"`
}
