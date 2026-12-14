package domain

import (
	"errors"
	"time"
)

// Deviation errors.
var (
	ErrDeviationNotFound = errors.New("deviation not found")

	// ErrDeviationNotDecidable means the deviation is not in a status the
	// requested decision can act on (clear and reject need OPEN; withdraw needs
	// OPEN or REJECTED).
	ErrDeviationNotDecidable = errors.New("deviation is not in a status this decision can act on")

	// ErrDeviationSelfDecision enforces segregation of duties: the principal who
	// raised a deviation may not clear or reject it.
	ErrDeviationSelfDecision = errors.New("principal may not clear or reject a deviation they raised")

	// ErrDeviationWithdrawNotRaiser means only the principal who raised a
	// deviation may withdraw it.
	ErrDeviationWithdrawNotRaiser = errors.New("only the principal who raised a deviation may withdraw it")

	// ErrDeviationContractStatus means deviations can only be raised against a
	// contract that has not yet been executed.
	ErrDeviationContractStatus = errors.New("deviations can only be raised against a DRAFT, REVIEW or APPROVED contract")

	// ErrDeviationsUncleared means the contract still has deviations that are
	// neither CLEARED nor WITHDRAWN, so it cannot be executed.
	ErrDeviationsUncleared = errors.New("contract has deviations that are not cleared")
)

// DeviationStatus is the lifecycle of one deviation.
type DeviationStatus string

const (
	DeviationStatusOpen      DeviationStatus = "OPEN"
	DeviationStatusCleared   DeviationStatus = "CLEARED"
	DeviationStatusRejected  DeviationStatus = "REJECTED"
	DeviationStatusWithdrawn DeviationStatus = "WITHDRAWN"
)

// Blocks reports whether a deviation in this status stops the contract from
// being executed. Only CLEARED and WITHDRAWN let it through.
func (s DeviationStatus) Blocks() bool {
	return s != DeviationStatusCleared && s != DeviationStatusWithdrawn
}

// DeviationRisk is the raiser's classification of how far the language departs
// from the standard.
type DeviationRisk string

const (
	DeviationRiskLow      DeviationRisk = "LOW"
	DeviationRiskMedium   DeviationRisk = "MEDIUM"
	DeviationRiskHigh     DeviationRisk = "HIGH"
	DeviationRiskCritical DeviationRisk = "CRITICAL"
)

// Valid reports whether r is one of the four known levels.
func (r DeviationRisk) Valid() bool {
	switch r {
	case DeviationRiskLow, DeviationRiskMedium, DeviationRiskHigh, DeviationRiskCritical:
		return true
	}
	return false
}

// DeviationDecision is what a principal does to a deviation.
type DeviationDecision string

const (
	DeviationDecisionClear    DeviationDecision = "CLEAR"
	DeviationDecisionReject   DeviationDecision = "REJECT"
	DeviationDecisionWithdraw DeviationDecision = "WITHDRAW"
)

// Deviation is a departure from standard clause language raised against one
// contract.
type Deviation struct {
	DeviationID     string          `json:"deviation_id"`
	ContractID      string          `json:"contract_id"`
	TenantID        string          `json:"tenant_id"`
	LegalEntityID   string          `json:"legal_entity_id"`
	ClauseID        *string         `json:"clause_id,omitempty"`
	DeviationRuleID *string         `json:"deviation_rule_id,omitempty"`
	Description     string          `json:"description"`
	RiskLevel       DeviationRisk   `json:"risk_level"`
	Status          DeviationStatus `json:"status"`
	RaisedBy        string          `json:"raised_by"`
	RaisedAt        time.Time       `json:"raised_at"`
	DecidedBy       *string         `json:"decided_by,omitempty"`
	DecidedAt       *time.Time      `json:"decided_at,omitempty"`
	DecisionNote    *string         `json:"decision_note,omitempty"`
}

// RaiseDeviationRequest is the body of POST /v1/contracts/{id}/deviations.
type RaiseDeviationRequest struct {
	ClauseID        *string       `json:"clause_id,omitempty"`
	DeviationRuleID *string       `json:"deviation_rule_id,omitempty"`
	Description     string        `json:"description"`
	RiskLevel       DeviationRisk `json:"risk_level"`
	RaisedBy        string        `json:"raised_by"`
}

// DecideDeviationRequest is the body of the clear, reject and withdraw routes.
type DecideDeviationRequest struct {
	Note      string `json:"note"`
	DecidedBy string `json:"decided_by"`
}
