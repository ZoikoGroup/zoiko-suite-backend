package domain

import (
	"regexp"
	"strings"
	"time"
)

// Cross-domain handoff (spec ZS-PP-HR-020-R V2.0 journey J06, AT-14, section 08
// "POST /v1/workforce/handoffs").
//
// A completed HR action is published to a consumer (today: Payroll). Three rules
// carry the spec:
//
//   - HR completion and consumer acknowledgement are DIFFERENT facts. The action
//     stays COMPLETED; the handoff has its own state, and a failed downstream
//     command is shown independently (AT-14).
//   - Nothing is implied complete until the consumer acknowledges: a handoff is
//     PENDING until an authoritative acknowledgement arrives. A rejection keeps
//     it visible and retryable; a retry is idempotent.
//   - The handoff is bound to the recorded HR decision (the completion receipt),
//     so a consumer is never sent something HR did not decide.
//
// Per owner decision D01 (5 Dec 2026): employee-master-svc stays the HR system
// of record; Payroll receives an event and acknowledges. Payroll modifies no HR
// source and nothing here modifies payroll data.

// HandoffPolicyVersion is stamped on every handoff receipt.
const HandoffPolicyVersion = "workforce-console-handoff-policy/1"

type HandoffState string

const (
	HandoffPending      HandoffState = "PENDING"
	HandoffAcknowledged HandoffState = "ACKNOWLEDGED"
	HandoffRejected     HandoffState = "REJECTED"
)

func (s HandoffState) Valid() bool {
	return s == HandoffPending || s == HandoffAcknowledged || s == HandoffRejected
}

type Destination string

// DestinationPayroll is the only consumer that exists. The spec also names
// "time" consumers; no ZoikoTime service is in this stack, so none is accepted
// rather than silently dropped.
const DestinationPayroll Destination = "PAYROLL"

func (d Destination) Valid() bool { return d == DestinationPayroll }

// HandoffTypes are the action types whose completion is an employment or leave
// change a consumer needs. Eligibility reviews and HR cases are not handed off.
func HandoffType(t ActionType) bool {
	return t == TypeOnboarding || t == TypeLeave || t == TypeLifecycle
}

// Outcome is what a consumer answers.
type Outcome string

const (
	OutcomeAccepted Outcome = "ACCEPTED"
	OutcomeRejected Outcome = "REJECTED"
)

func (o Outcome) Valid() bool { return o == OutcomeAccepted || o == OutcomeRejected }

const (
	MaxAckRefLen     = 200
	MaxReasonCodeLen = 64
)

// reasonCodePattern keeps a rejection reason a short fixed-vocabulary code, never
// free text: the consumer must not copy a name or finding back into the register.
var reasonCodePattern = regexp.MustCompile(`^[A-Z0-9_]{1,64}$`)

func ValidReasonCode(s string) bool { return reasonCodePattern.MatchString(s) }

// Handoff is one publication of a completed action to a consumer.
type Handoff struct {
	HandoffID      string       `json:"handoff_id"`
	TenantID       string       `json:"tenant_id"`
	LegalEntityID  string       `json:"legal_entity_id"`
	ActionID       string       `json:"action_id"`
	ActionType     ActionType   `json:"action_type"`
	EmployeeID     *string      `json:"employee_id,omitempty"`
	Destination    Destination  `json:"destination"`
	SourceEventID  string       `json:"source_event_id"`
	ActionVersion  int          `json:"action_version"`
	State          HandoffState `json:"handoff_state"`
	Attempts       int          `json:"attempts"`
	AckRef         *string      `json:"ack_ref,omitempty"`
	ReasonCode     *string      `json:"reason_code,omitempty"`
	RequestedBy    string       `json:"requested_by"`
	AcknowledgedBy *string      `json:"acknowledged_by,omitempty"`
	AcknowledgedAt *time.Time   `json:"acknowledged_at,omitempty"`
	PrivacyClass   PrivacyClass `json:"privacy_class"`
	RowVersion     int          `json:"row_version"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
	// Redacted is true when the employee link was withheld from this caller.
	Redacted bool `json:"redacted,omitempty"`
}

type CreateHandoffRequest struct {
	ActionID    string      `json:"action_id"`
	Destination Destination `json:"destination"`
	// Version is the action's row_version the caller saw: a stale console cannot
	// hand off something that changed.
	Version int `json:"version"`
	// SourceEventID, when sent, must be the action's completion receipt. It is
	// optional because the server can derive it; sending it asserts which HR
	// decision is being published.
	SourceEventID string `json:"source_event_id,omitempty"`
}

type AcknowledgeRequest struct {
	ExpectedVersion int     `json:"expected_version"`
	Outcome         Outcome `json:"outcome"`
	AckRef          string  `json:"ack_ref,omitempty"`
	ReasonCode      string  `json:"reason_code,omitempty"`
}

type RetryRequest struct {
	ExpectedVersion int `json:"expected_version"`
}

type HandoffReceiptKind string

const (
	HandoffReceiptRequested    HandoffReceiptKind = "REQUESTED"
	HandoffReceiptAcknowledged HandoffReceiptKind = "ACKNOWLEDGED"
	HandoffReceiptRejected     HandoffReceiptKind = "REJECTED"
	HandoffReceiptRetried      HandoffReceiptKind = "RETRIED"
)

// HandoffReceipt is the immutable record of one handoff step, written in the
// same transaction as the change. A correction is a new receipt.
type HandoffReceipt struct {
	Seq              int64              `json:"seq"`
	ReceiptID        string             `json:"receipt_id"`
	TenantID         string             `json:"tenant_id"`
	HandoffID        string             `json:"handoff_id"`
	Kind             HandoffReceiptKind `json:"kind"`
	FromState        *HandoffState      `json:"from_state,omitempty"`
	ToState          HandoffState       `json:"to_state"`
	ActorID          string             `json:"actor_id"`
	AckRef           *string            `json:"ack_ref,omitempty"`
	ReasonCode       *string            `json:"reason_code,omitempty"`
	PolicyVersion    string             `json:"policy_version"`
	ResultingVersion int                `json:"resulting_version"`
	IdempotencyKey   string             `json:"idempotency_key"`
	CorrelationID    string             `json:"correlation_id"`
	OccurredAt       time.Time          `json:"occurred_at"`
}

type HandoffResult struct {
	Handoff  Handoff        `json:"handoff"`
	Receipt  HandoffReceipt `json:"receipt"`
	Replayed bool           `json:"replayed"`
}

// Authorization actions evaluated by authorization-svc. Separate grants: asking
// for a handoff, seeing one and answering one are different powers, and the
// answering one belongs to the consumer's service identity, not to HR staff.
const (
	ActionHandoffView        = "WORKFORCE_HANDOFF_VIEW"
	ActionHandoffCreate      = "WORKFORCE_HANDOFF_CREATE"
	ActionHandoffAcknowledge = "WORKFORCE_HANDOFF_ACKNOWLEDGE"
)

const (
	ErrActionNotCompleted  = errorString("only a completed action can be handed off")
	ErrNotHandoffType      = errorString("this action type is not handed off to a consumer")
	ErrNoEmployeeLink      = errorString("the action has no employee link to hand off")
	ErrSourceEventMismatch = errorString("source_event_id is not this action's completion record")
	ErrHandoffExists       = errorString("this action is already handed off to that destination; retry a rejected one instead")
	ErrHandoffNotFound     = errorString("handoff not found")
	ErrHandoffTransition   = errorString("the handoff cannot move from its current state")
	ErrSelfAcknowledge     = errorString("the requester cannot acknowledge their own handoff")
	ErrInvalidAcknowledge  = errorString("the acknowledgement is not valid")
	ErrNoCompletionRecord  = errorString("the action has no completion record to bind the handoff to")
)

// ValidateAcknowledge checks the consumer's answer. An acceptance carries no
// reason code; a rejection must carry one so a retry knows what to fix.
func ValidateAcknowledge(req AcknowledgeRequest) error {
	if !req.Outcome.Valid() || req.ExpectedVersion < 1 {
		return ErrInvalidAcknowledge
	}
	if len(req.AckRef) > MaxAckRefLen {
		return ErrInvalidAcknowledge
	}
	req.ReasonCode = strings.TrimSpace(req.ReasonCode)
	if req.Outcome == OutcomeRejected && !ValidReasonCode(req.ReasonCode) {
		return ErrInvalidAcknowledge
	}
	if req.Outcome == OutcomeAccepted && req.ReasonCode != "" {
		return ErrInvalidAcknowledge
	}
	return nil
}

// GuardCreate decides whether an action may be handed off. completionReceipt is
// the id of the receipt that recorded the move to COMPLETED ("" if none).
func GuardCreate(a Action, req CreateHandoffRequest, completionReceipt string) error {
	if a.State != StateCompleted {
		return ErrActionNotCompleted
	}
	if !HandoffType(a.ActionType) {
		return ErrNotHandoffType
	}
	if a.EmployeeID == nil || *a.EmployeeID == "" {
		return ErrNoEmployeeLink
	}
	if a.RowVersion != req.Version {
		return ErrVersionConflict
	}
	if completionReceipt == "" {
		return ErrNoCompletionRecord
	}
	if req.SourceEventID != "" && req.SourceEventID != completionReceipt {
		return ErrSourceEventMismatch
	}
	return nil
}

// GuardAcknowledge decides whether the caller may answer this handoff now.
func GuardAcknowledge(h Handoff, actor string, req AcknowledgeRequest) error {
	if err := ValidateAcknowledge(req); err != nil {
		return err
	}
	if h.RowVersion != req.ExpectedVersion {
		return ErrVersionConflict
	}
	if h.State != HandoffPending {
		return ErrHandoffTransition
	}
	if actor == h.RequestedBy {
		return ErrSelfAcknowledge
	}
	return nil
}

// GuardRetry allows only a rejected handoff to be sent again.
func GuardRetry(h Handoff, req RetryRequest) error {
	if req.ExpectedVersion < 1 || h.RowVersion != req.ExpectedVersion {
		return ErrVersionConflict
	}
	if h.State != HandoffRejected {
		return ErrHandoffTransition
	}
	return nil
}
