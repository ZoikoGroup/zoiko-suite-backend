package domain

import (
	"errors"
	"strings"
	"time"
)

// Dispute resolution path (migration 000007). A dispute is its own aggregate with its own states; it does not
// change obligations.status. While it is open it holds the obligation: no breach may be recorded and the due sweep
// and overdue lists leave the obligation alone.

var (
	ErrDisputeNotFound = errors.New("dispute not found")

	// ErrDisputeOpen means the obligation already has an open dispute (a second cannot be raised) or, for
	// RecordBreach, that an open dispute holds the obligation.
	ErrDisputeOpen = errors.New("the obligation has an open dispute")

	// ErrDisputeWrongStatus means the dispute is not in a status the command may act from.
	ErrDisputeWrongStatus = errors.New("dispute is not in the required status for this action")

	// ErrDisputeWithdrawOnlyRaiser means only the principal who raised a dispute may withdraw it.
	ErrDisputeWithdrawOnlyRaiser = errors.New("only the principal who raised the dispute may withdraw it")

	// ErrDisputeSegregationOfDuties is the maker-checker rule: reviewing or resolving a dispute needs a different
	// principal than the one who raised it.
	ErrDisputeSegregationOfDuties = errors.New("the principal who raised the dispute may not review or resolve it")
)

type DisputeStatus string

const (
	DisputeRaised      DisputeStatus = "RAISED"
	DisputeUnderReview DisputeStatus = "UNDER_REVIEW"
	DisputeEscalated   DisputeStatus = "ESCALATED"
	DisputeResolved    DisputeStatus = "RESOLVED"
	DisputeWithdrawn   DisputeStatus = "WITHDRAWN"
)

// IsOpen reports whether the dispute still holds its obligation.
func (s DisputeStatus) IsOpen() bool {
	return s == DisputeRaised || s == DisputeUnderReview || s == DisputeEscalated
}

type Dispute struct {
	DisputeID            string        `json:"dispute_id"`
	TenantID             string        `json:"tenant_id"`
	ObligationID         string        `json:"obligation_id"`
	LegalEntityID        string        `json:"legal_entity_id"`
	Status               DisputeStatus `json:"status"`
	Reason               string        `json:"reason"`
	CounterpartyPosition string        `json:"counterparty_position,omitempty"`
	EvidenceRefs         []string      `json:"evidence_refs"`
	RaisedBy             string        `json:"raised_by"`
	RaisedAt             time.Time     `json:"raised_at"`
	ReviewStartedBy      *string       `json:"review_started_by,omitempty"`
	ReviewStartedAt      *time.Time    `json:"review_started_at,omitempty"`
	EscalatedBy          *string       `json:"escalated_by,omitempty"`
	EscalatedAt          *time.Time    `json:"escalated_at,omitempty"`
	EscalationReason     *string       `json:"escalation_reason,omitempty"`
	ResolvedBy           *string       `json:"resolved_by,omitempty"`
	ResolvedAt           *time.Time    `json:"resolved_at,omitempty"`
	Resolution           *string       `json:"resolution,omitempty"`
	WithdrawnBy          *string       `json:"withdrawn_by,omitempty"`
	WithdrawnAt          *time.Time    `json:"withdrawn_at,omitempty"`
	WithdrawalReason     *string       `json:"withdrawal_reason,omitempty"`
	UpdatedAt            time.Time     `json:"updated_at"`
	// RowVersion is the dispute's optimistic-concurrency token (1 on creation, +1 per change).
	RowVersion int64 `json:"row_version"`
}

// DisputeEvent is one append-only history row.
type DisputeEvent struct {
	Seq           int       `json:"seq"`
	FromStatus    string    `json:"from_status,omitempty"`
	ToStatus      string    `json:"to_status"`
	ActorID       string    `json:"actor_id"`
	Note          string    `json:"note,omitempty"`
	EvidenceRefs  []string  `json:"evidence_refs"`
	CorrelationID string    `json:"correlation_id,omitempty"`
	OccurredAt    time.Time `json:"occurred_at"`
}

// DisputeDetail is a dispute with its history.
type DisputeDetail struct {
	Dispute
	History []DisputeEvent `json:"history"`
}

type RaiseDisputeRequest struct {
	RaisedBy             string   `json:"raised_by,omitempty"`
	Reason               string   `json:"reason"`
	CounterpartyPosition string   `json:"counterparty_position,omitempty"`
	EvidenceRefs         []string `json:"evidence_refs"`
}

type StartDisputeReviewRequest struct {
	ReviewedBy string `json:"reviewed_by,omitempty"`
	Note       string `json:"note,omitempty"`
}

type ResolveDisputeRequest struct {
	ResolvedBy   string   `json:"resolved_by,omitempty"`
	Resolution   string   `json:"resolution"`
	EvidenceRefs []string `json:"evidence_refs"`
}

type EscalateDisputeRequest struct {
	EscalatedBy      string `json:"escalated_by,omitempty"`
	EscalationReason string `json:"escalation_reason"`
}

type WithdrawDisputeRequest struct {
	WithdrawnBy      string `json:"withdrawn_by,omitempty"`
	WithdrawalReason string `json:"withdrawal_reason"`
}

func cleanRefs(refs []string) []string {
	out := []string{}
	for _, r := range refs {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

func (r *RaiseDisputeRequest) Validate() error {
	r.Reason, r.CounterpartyPosition = strings.TrimSpace(r.Reason), strings.TrimSpace(r.CounterpartyPosition)
	r.EvidenceRefs = cleanRefs(r.EvidenceRefs)
	if r.Reason == "" {
		return InvalidFact("reason is required")
	}
	if len(r.EvidenceRefs) == 0 {
		return ErrEvidenceRequired
	}
	return nil
}

func (r *ResolveDisputeRequest) Validate() error {
	r.Resolution = strings.TrimSpace(r.Resolution)
	r.EvidenceRefs = cleanRefs(r.EvidenceRefs)
	if r.Resolution == "" {
		return InvalidFact("resolution is required")
	}
	if len(r.EvidenceRefs) == 0 {
		return ErrEvidenceRequired
	}
	return nil
}

func (r *EscalateDisputeRequest) Validate() error {
	if r.EscalationReason = strings.TrimSpace(r.EscalationReason); r.EscalationReason == "" {
		return InvalidFact("escalation_reason is required")
	}
	return nil
}

func (r *WithdrawDisputeRequest) Validate() error {
	if r.WithdrawalReason = strings.TrimSpace(r.WithdrawalReason); r.WithdrawalReason == "" {
		return InvalidFact("withdrawal_reason is required")
	}
	return nil
}
