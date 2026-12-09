package domain

import (
	"errors"
	"time"
)

// Receipt outcomes a repository can report.
const (
	ReceiptAck    = "ACK"
	ReceiptFailed = "FAILED"
)

// Per-target preservation state, derived from the latest receipt and the hold's
// current scope_revision. A receipt for an older scope is STALE: it says nothing
// about what the hold covers now.
const (
	TargetPending      = "PENDING"
	TargetAcknowledged = "ACKNOWLEDGED"
	TargetFailed       = "FAILED"
	TargetStale        = "STALE"
)

// Coverage states. There is deliberately no percentage: 4 of 5 acknowledged is
// PARTIALLY_APPLIED, never "80% protected".
const (
	CoverageNoTargets        = "NO_TARGETS"
	CoverageComplete         = "COMPLETE"
	CoveragePartiallyApplied = "PARTIALLY_APPLIED"
)

// HoldTarget is a system the hold must be preserved in, with the latest receipt.
type HoldTarget struct {
	TargetID    string    `json:"target_id"`
	LegalHoldID string    `json:"legal_hold_id"`
	TargetType  string    `json:"target_type"`
	TargetRef   string    `json:"target_ref"`
	CreatedBy   string    `json:"created_by_principal_id"`
	CreatedAt   time.Time `json:"created_at"`

	State                 string     `json:"state"`
	ReceiptOutcome        *string    `json:"receipt_outcome"`
	ReceiptScopeRevision  *int       `json:"receipt_scope_revision"`
	ConnectorVersion      *string    `json:"connector_version"`
	ProtectedVersionCount *int       `json:"protected_version_count"`
	CheckpointAt          *time.Time `json:"last_checkpoint_at"`
	FailureReason         *string    `json:"failure_reason"`
	ReceiptRecordedBy     *string    `json:"receipt_recorded_by_principal_id"`
	ReceiptRecordedAt     *time.Time `json:"receipt_recorded_at"`
}

// ComputeTargetState derives the state from the receipt against the hold's scope.
func ComputeTargetState(outcome *string, receiptScope *int, holdScope int) string {
	if outcome == nil || receiptScope == nil {
		return TargetPending
	}
	if *receiptScope != holdScope {
		return TargetStale
	}
	if *outcome == ReceiptFailed {
		return TargetFailed
	}
	return TargetAcknowledged
}

// HoldCoverage reports preservation coverage as separate counts. It does not
// describe central enforcement (see LegalHold.BlocksDisposition) and does not
// claim storage-level protection: it counts receipts only.
type HoldCoverage struct {
	LegalHoldID   string       `json:"legal_hold_id"`
	ScopeRevision int          `json:"scope_revision"`
	State         string       `json:"state"`
	Total         int          `json:"targets_total"`
	Acknowledged  int          `json:"acknowledged_current"`
	Stale         int          `json:"stale"`
	Failed        int          `json:"failed"`
	Pending       int          `json:"pending"`
	Unresolved    []HoldTarget `json:"unresolved_targets"`
	Targets       []HoldTarget `json:"targets"`
}

// BuildCoverage summarises targets. Complete only when there is at least one target
// and every one has a current acknowledgement.
func BuildCoverage(holdID string, scopeRevision int, targets []HoldTarget) HoldCoverage {
	c := HoldCoverage{LegalHoldID: holdID, ScopeRevision: scopeRevision, Total: len(targets),
		Targets: targets, Unresolved: []HoldTarget{}}
	if c.Targets == nil {
		c.Targets = []HoldTarget{}
	}
	for _, t := range targets {
		switch t.State {
		case TargetAcknowledged:
			c.Acknowledged++
			continue
		case TargetStale:
			c.Stale++
		case TargetFailed:
			c.Failed++
		default:
			c.Pending++
		}
		c.Unresolved = append(c.Unresolved, t)
	}
	switch {
	case c.Total == 0:
		c.State = CoverageNoTargets
	case c.Acknowledged == c.Total:
		c.State = CoverageComplete
	default:
		c.State = CoveragePartiallyApplied
	}
	return c
}

// AddTargetInput registers a target.
type AddTargetInput struct {
	HoldID, CallerTenantID, Actor string
	TargetType, TargetRef         string
}

// ReceiptInput is a repository's report on one hold target.
type ReceiptInput struct {
	HoldID, TargetID, CallerTenantID, Actor string
	Outcome                                 string
	ScopeRevision                           int
	ConnectorVersion                        string
	ProtectedVersionCount                   *int
	CheckpointAt                            *time.Time
	FailureReason                           string
}

// AmendInput changes what a hold says. It never changes the enforcement scope
// (record class, tenant, entity), so protection is not interrupted.
type AmendInput struct {
	ID, CallerTenantID, Actor string
	// ExpectedRevision is required.
	ExpectedRevision  int
	Reason            string
	ScopeDescription  *string
	CustodiansObjects *[]string
	Authority         *string
	Title             *string
	MatterRef         *string
	OwnerPrincipalID  *string
	ReviewCadenceDays *int
}

// Errors.
var (
	ErrTargetNotFound = errors.New("hold target not found")
	ErrTargetExists   = errors.New("target already registered for this hold")
	// ErrReceiptStale: the receipt names a scope_revision other than the hold's
	// current one. An old acknowledgement must not count for the amended scope.
	ErrReceiptStale   = errors.New("receipt is for a different scope revision than the hold's current one; it was not recorded")
	ErrReceiptInvalid = errors.New("invalid receipt")
	ErrAmendNoChange  = errors.New("amendment changes nothing")
)
