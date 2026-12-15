// Package domain holds the Workforce Console register's rules.
//
// Source: ZS-PP-HR-020-R V2.0 (Dashboard 20, HR & Workforce Console), sections
// 05 (state machine and immutable decision evidence), 06 (permissions, SoD)
// and 08 (API contracts). The service owns the REGISTER of workforce actions
// and their decision receipts; the source records (leave requests, HR cases,
// compliance alerts, employees) stay with their owning services, linked by
// source_service + source_ref.
package domain

import (
	"errors"
	"strings"
	"time"
)

// PolicyVersion is stamped on every decision receipt so a later reader can tell
// which rule set judged the transition (spec section 05: "effective rule/policy
// version"). Bump it when the guards below change.
const PolicyVersion = "workforce-console-transition-policy/1"

type State string

const (
	StateOpen          State = "OPEN"
	StateInProgress    State = "IN_PROGRESS"
	StateWaitingReview State = "WAITING_REVIEW"
	StateBlocked       State = "BLOCKED"
	StateCompleted     State = "COMPLETED"
	StateCancelled     State = "CANCELLED"
)

var AllStates = []State{StateOpen, StateInProgress, StateWaitingReview, StateBlocked, StateCompleted, StateCancelled}

func (s State) Valid() bool {
	for _, v := range AllStates {
		if v == s {
			return true
		}
	}
	return false
}

func (s State) Terminal() bool { return s == StateCompleted || s == StateCancelled }

type ActionType string

const (
	TypeOnboarding  ActionType = "ONBOARDING"
	TypeLeave       ActionType = "LEAVE"
	TypeEligibility ActionType = "ELIGIBILITY"
	TypeHRCase      ActionType = "HR_CASE"
	TypeLifecycle   ActionType = "LIFECYCLE"
)

func (t ActionType) Valid() bool {
	switch t {
	case TypeOnboarding, TypeLeave, TypeEligibility, TypeHRCase, TypeLifecycle:
		return true
	}
	return false
}

type PrivacyClass string

const (
	PrivacyInternal   PrivacyClass = "INTERNAL"
	PrivacyRestricted PrivacyClass = "RESTRICTED"
	PrivacyPrivileged PrivacyClass = "PRIVILEGED"
)

func (p PrivacyClass) Valid() bool {
	return p == PrivacyInternal || p == PrivacyRestricted || p == PrivacyPrivileged
}

const (
	MaxEvidenceRefs   = 20
	MaxEvidenceRefLen = 2000
	MaxReasonLen      = 2000
)

// Action is one register entry.
type Action struct {
	ActionID      string       `json:"action_id"`
	TenantID      string       `json:"tenant_id"`
	LegalEntityID string       `json:"legal_entity_id"`
	ActionType    ActionType   `json:"action_type"`
	SourceService string       `json:"source_service"`
	SourceRef     string       `json:"source_ref"`
	EmployeeID    *string      `json:"employee_id,omitempty"`
	Title         string       `json:"title"`
	OwnerRole     string       `json:"owner_role"`
	AssignedTo    *string      `json:"assigned_to,omitempty"`
	DueAt         *time.Time   `json:"due_at,omitempty"`
	Timezone      string       `json:"timezone"`
	State         State        `json:"action_state"`
	PrivacyClass  PrivacyClass `json:"privacy_class"`
	EvidenceRefs  []string     `json:"evidence_refs"`
	SubmittedBy   *string      `json:"submitted_by,omitempty"`
	RowVersion    int          `json:"row_version"`
	CreatedBy     string       `json:"created_by"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	// Overdue is derived in SQL from due_at, the action's own time zone and the
	// state. It never replaces State (spec section 05).
	Overdue bool `json:"overdue"`
	// Redacted is true when privileged fields were withheld from this caller.
	Redacted bool `json:"redacted,omitempty"`
}

type RegisterRequest struct {
	LegalEntityID string       `json:"legal_entity_id"`
	ActionType    ActionType   `json:"action_type"`
	SourceService string       `json:"source_service"`
	SourceRef     string       `json:"source_ref"`
	EmployeeID    *string      `json:"employee_id,omitempty"`
	Title         string       `json:"title"`
	OwnerRole     string       `json:"owner_role"`
	AssignedTo    string       `json:"assigned_to,omitempty"`
	DueAt         string       `json:"due_at,omitempty"` // YYYY-MM-DD or RFC 3339
	Timezone      string       `json:"timezone,omitempty"`
	PrivacyClass  PrivacyClass `json:"privacy_class,omitempty"`
}

type AssignRequest struct {
	ExpectedVersion int    `json:"expected_version"`
	AssignedTo      string `json:"assigned_to"`
	Reason          string `json:"reason,omitempty"`
}

type TransitionRequest struct {
	ExpectedVersion int    `json:"expected_version"`
	NextState       State  `json:"next_state"`
	Reason          string `json:"reason,omitempty"`
	EvidenceRef     string `json:"evidence_ref,omitempty"`
}

type ReceiptKind string

const (
	ReceiptRegistered ReceiptKind = "REGISTERED"
	ReceiptAssigned   ReceiptKind = "ASSIGNED"
	ReceiptTransition ReceiptKind = "TRANSITION"
)

// Receipt is the immutable decision record written in the same transaction as
// the state change. It is never updated or deleted; a correction is a new
// receipt (AT-22). The database enforces that with a trigger.
type Receipt struct {
	Seq              int64       `json:"seq"`
	ReceiptID        string      `json:"receipt_id"`
	TenantID         string      `json:"tenant_id"`
	ActionID         string      `json:"action_id"`
	Kind             ReceiptKind `json:"kind"`
	FromState        *State      `json:"from_state,omitempty"`
	ToState          State       `json:"to_state"`
	ActorID          string      `json:"actor_id"`
	Reason           *string     `json:"reason,omitempty"`
	EvidenceRef      *string     `json:"evidence_ref,omitempty"`
	PolicyVersion    string      `json:"policy_version"`
	ResultingVersion int         `json:"resulting_version"`
	IdempotencyKey   string      `json:"idempotency_key"`
	CorrelationID    string      `json:"correlation_id"`
	OccurredAt       time.Time   `json:"occurred_at"`
	Redacted         bool        `json:"redacted,omitempty"`
}

// Result of a state-changing command.
type Result struct {
	Action   Action  `json:"action"`
	Receipt  Receipt `json:"receipt"`
	Replayed bool    `json:"replayed"`
}

// Authorization actions evaluated by authorization-svc.
const (
	ActionView           = "WORKFORCE_ACTION_VIEW"
	ActionViewPrivileged = "WORKFORCE_ACTION_VIEW_PRIVILEGED"
	ActionRegister       = "WORKFORCE_ACTION_REGISTER"
	ActionAssign         = "WORKFORCE_ACTION_ASSIGN"
	ActionTransition     = "WORKFORCE_ACTION_TRANSITION"
	ActionVerify         = "WORKFORCE_ACTION_VERIFY"
	ActionCancel         = "WORKFORCE_ACTION_CANCEL"
)

// edge is one row of the spec's section 05 table.
type edge struct{ from, to State }

var edges = map[edge]bool{
	{StateOpen, StateInProgress}:          true,
	{StateInProgress, StateWaitingReview}: true,
	{StateInProgress, StateBlocked}:       true,
	{StateWaitingReview, StateCompleted}:  true,
	{StateWaitingReview, StateInProgress}: true,
	{StateBlocked, StateInProgress}:       true,
	{StateOpen, StateCancelled}:           true,
	{StateInProgress, StateCancelled}:     true,
}

// NextStates lists where an action may move from a state.
func NextStates(from State) []State {
	var out []State
	for _, to := range AllStates {
		if edges[edge{from, to}] {
			out = append(out, to)
		}
	}
	return out
}

// RequiredAction names the authorization action a transition needs. Completion
// by an independent verifier and cancellation are separate grants so a tenant
// can give people the right to work an action without the right to close it.
func RequiredAction(from, to State) string {
	switch {
	case to == StateCompleted:
		return ActionVerify
	case to == StateCancelled:
		return ActionCancel
	default:
		return ActionTransition
	}
}

// reasonRequired: every transition except starting work and submitting for
// review carries an explicit reason (spec section 05 guards).
func reasonRequired(from, to State) bool {
	if from == StateOpen && to == StateInProgress {
		return false
	}
	if from == StateInProgress && to == StateWaitingReview {
		return false
	}
	return true
}

type errorString string

func (e errorString) Error() string { return string(e) }

var (
	ErrNotFound           = errorString("workforce action not found")
	ErrVersionConflict    = errorString("the action changed since it was read; reload and retry")
	ErrInvalidTransition  = errorString("transition is not allowed from the current state")
	ErrReasonRequired     = errorString("a reason is required for this transition")
	ErrNotAssigned        = errorString("only the assigned actor may start this action")
	ErrEvidenceRequired   = errorString("evidence is required before submitting for review")
	ErrSeparationOfDuties = errorString("the verifier must differ from the actor who submitted it for review")
	ErrTerminal           = errorString("the action is in a final state")
	ErrIdempotencyReuse   = errorString("idempotency key was already used for a different command")

	// Mandatory onboarding prerequisite (AT-10, decision D04): identity and
	// eligibility. The texts are fixed: they never carry an alert, a name or a finding.
	ErrPrerequisitesUnmet       = errorString("a mandatory onboarding prerequisite is not met: the worker has an open work-eligibility alert")
	ErrPrerequisitesUnavailable = errorString("the onboarding prerequisites could not be checked, so nothing was changed")

	ErrAuthorizationDenied     = errorString("authorization denied for workforce action")
	ErrAuthzServiceUnavailable = errorString("authorization-svc unavailable")
	ErrIdentityMissing         = errorString("caller identity missing")
)

// Guard evaluates the server-side guards for a transition against the action
// as currently stored. It is pure so it can run inside the locking transaction
// and be unit tested without a database. It returns the evidence list to store
// (existing refs plus the one supplied, when any).
func Guard(a Action, actor string, req TransitionRequest) ([]string, error) {
	if a.State.Terminal() {
		return nil, ErrTerminal
	}
	if !edges[edge{a.State, req.NextState}] {
		return nil, ErrInvalidTransition
	}
	if reasonRequired(a.State, req.NextState) && strings.TrimSpace(req.Reason) == "" {
		return nil, ErrReasonRequired
	}
	evidence := append([]string(nil), a.EvidenceRefs...)
	if e := strings.TrimSpace(req.EvidenceRef); e != "" {
		evidence = append(evidence, e)
	}
	switch {
	case a.State == StateOpen && req.NextState == StateInProgress:
		if a.AssignedTo == nil || *a.AssignedTo != actor {
			return nil, ErrNotAssigned
		}
	case a.State == StateInProgress && req.NextState == StateWaitingReview:
		if len(evidence) == 0 {
			return nil, ErrEvidenceRequired
		}
	case a.State == StateWaitingReview && req.NextState == StateCompleted:
		if a.SubmittedBy != nil && *a.SubmittedBy == actor {
			return nil, ErrSeparationOfDuties
		}
	}
	return evidence, nil
}

// IsConflict reports the errors that map to HTTP 409.
func IsConflict(err error) bool {
	return errors.Is(err, ErrVersionConflict) || errors.Is(err, ErrInvalidTransition) || errors.Is(err, ErrTerminal)
}

// NeedsEligibilityCheck says whether moving a to next is guarded by the
// mandatory "identity and eligibility" prerequisite (spec AT-10, owner decision
// D04, 7 Dec 2026): an onboarding action that names an employee may not be
// submitted for review or completed while that worker has an open
// work-eligibility alert. Both moves are guarded: an alert can be raised
// between submission and verification, and completion must not pass it.
// Cancelling, blocking and reopening are never held by it.
func NeedsEligibilityCheck(a Action, next State) bool {
	return a.ActionType == TypeOnboarding &&
		a.EmployeeID != nil && *a.EmployeeID != "" &&
		(next == StateWaitingReview || next == StateCompleted)
}
