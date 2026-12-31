package domain

import "time"

// =============================================================================
// WF-S24: Operator repair (R-001 §4.4, R-INV-25/26, NP-30; tracker D2-6.F30)
// =============================================================================
//
// An operator action repairs one workflow instance (or re-queues one parked
// outbox event) from a fixed catalogue. Low-risk kinds run as soon as they are
// asked for; high-risk kinds wait for a second person, and the requester can
// never be that person (store check and database CHECK). Every executed action
// goes through the instance's normal transition path, so it leaves a
// transition, an event and a governance-ledger record like any other change.
// An operator action never changes a definition version or a past result.

// OperatorActionKind represents the type of operator repair action.
type OperatorActionKind string

const (
	OperatorActionRetryTimer          OperatorActionKind = "RETRY_TIMER"
	OperatorActionRecomputeNextAction OperatorActionKind = "RECOMPUTE_NEXT_ACTION"
	OperatorActionForceEscalate       OperatorActionKind = "FORCE_ESCALATE"
	OperatorActionForceExpire         OperatorActionKind = "FORCE_EXPIRE"
	OperatorActionRequeueParkedEvent  OperatorActionKind = "REQUEUE_PARKED_EVENT"
	OperatorActionReleaseClaim        OperatorActionKind = "RELEASE_CLAIM"
)

// Valid reports whether k is in the catalogue.
func (k OperatorActionKind) Valid() bool {
	switch k {
	case OperatorActionRetryTimer, OperatorActionRecomputeNextAction, OperatorActionForceEscalate,
		OperatorActionForceExpire, OperatorActionRequeueParkedEvent, OperatorActionReleaseClaim:
		return true
	}
	return false
}

// HighRisk kinds change who decides or end the instance, or take work away
// from a person: they wait for a second person's approval.
func (k OperatorActionKind) HighRisk() bool {
	return k == OperatorActionForceEscalate || k == OperatorActionForceExpire || k == OperatorActionReleaseClaim
}

// TargetsOutboxEvent kinds act on one outbox event, not on an instance.
func (k OperatorActionKind) TargetsOutboxEvent() bool {
	return k == OperatorActionRequeueParkedEvent
}

// OperatorActionStatus represents the status of an operator action.
type OperatorActionStatus string

const (
	OperatorActionStatusPending  OperatorActionStatus = "PENDING"
	OperatorActionStatusApproved OperatorActionStatus = "APPROVED"
	OperatorActionStatusRejected OperatorActionStatus = "REJECTED"
	OperatorActionStatusExecuted OperatorActionStatus = "EXECUTED"
	OperatorActionStatusExpired  OperatorActionStatus = "EXPIRED"
)

// OperatorAction represents an operator repair action.
type OperatorAction struct {
	OperatorActionID   string               `json:"operator_action_id"`
	TenantID           string               `json:"tenant_id"`
	WorkflowInstanceID *string              `json:"workflow_instance_id,omitempty"`
	OutboxEventID      *string              `json:"outbox_event_id,omitempty"`
	Kind               OperatorActionKind   `json:"kind"`
	Status             OperatorActionStatus `json:"status"`
	Reason             string               `json:"reason"`
	Scope              *string              `json:"scope,omitempty"`
	EvidenceRefs       []string             `json:"evidence_refs"`
	RequestedBy        string               `json:"requested_by"`
	RequestedAt        time.Time            `json:"requested_at"`
	ApprovedBy         *string              `json:"approved_by,omitempty"`
	ApprovedAt         *time.Time           `json:"approved_at,omitempty"`
	RejectedBy         *string              `json:"rejected_by,omitempty"`
	RejectedAt         *time.Time           `json:"rejected_at,omitempty"`
	RejectionReason    *string              `json:"rejection_reason,omitempty"`
	ExecutedAt         *time.Time           `json:"executed_at,omitempty"`
	ExecutionResult    *string              `json:"execution_result,omitempty"`
	RequiresApproval   bool                 `json:"requires_approval"`
	CreatedAt          time.Time            `json:"created_at"`
	UpdatedAt          time.Time            `json:"updated_at"`
	RowVersion         int                  `json:"row_version"`
}

type CreateOperatorActionParams struct {
	WorkflowInstanceID *string
	OutboxEventID      *string
	Kind               OperatorActionKind
	Reason             string
	Scope              *string
	EvidenceRefs       []string
	ActorPrincipalID   string
	// Authority is the requester's authorization decision; a low-risk kind
	// executes under it at once.
	Authority ActionAuthority
	Meta      CommandMeta
}

type ApproveOperatorActionParams struct {
	OperatorActionID string
	ActorPrincipalID string
	Authority        ActionAuthority
	Meta             CommandMeta
}

type RejectOperatorActionParams struct {
	OperatorActionID string
	ActorPrincipalID string
	Reason           string
	Meta             CommandMeta
}

type ListOperatorActionsFilter struct {
	TenantID           string
	WorkflowInstanceID *string
	Status             OperatorActionStatus
	Kind               OperatorActionKind
	Limit              int
	Cursor             *PaginationCursor
}

// ParkedOutboxEvent is an outbox row whose delivery gave up (the relay's
// attempt budget is spent). It waits for an operator to re-queue it.
type ParkedOutboxEvent struct {
	OutboxEventID   string    `json:"outbox_event_id"`
	Destination     string    `json:"destination"`
	AggregateType   string    `json:"aggregate_type"`
	AggregateID     string    `json:"aggregate_id"`
	EventType       string    `json:"event_type"`
	LegalEntityID   *string   `json:"legal_entity_id,omitempty"`
	PublishAttempts int       `json:"publish_attempts"`
	LastError       *string   `json:"last_error,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

var ErrOperatorActionNotFound = errorString("operator action not found")
var ErrOperatorActionRequesterCannotApprove = errorString("requester cannot approve their own operator action")
var ErrOperatorActionNotPending = errorString("operator action is not waiting for a decision")
var ErrOutboxEventNotParked = errorString("outbox event is not parked")

// =============================================================================
// WF-S25: Emergency approval (R-001 §5.4, R-INV-12; tracker D2-6.F31)
// =============================================================================
//
// An emergency approval decides the current stage under a live break-glass
// session. It may bypass only the conditions the definition allows (QUORUM:
// one decision stands for the pool; TIMING: an overdue or escalated stage),
// never the actor's authorization: authorization-svc must grant
// WORKFLOW_APPROVE through the named session. The other stages still run, and
// a mandatory post-action review work item is opened that the actor cannot
// complete.

// EmergencyCondition represents the condition an emergency approval bypasses.
type EmergencyCondition string

const (
	EmergencyConditionQuorum EmergencyCondition = "QUORUM"
	EmergencyConditionTiming EmergencyCondition = "TIMING"
)

// EmergencyReviewItemType is the work item a post-action review is filed as.
const EmergencyReviewItemType = "EMERGENCY_REVIEW"

// EmergencyApproval represents an emergency approval.
type EmergencyApproval struct {
	EmergencyApprovalID string               `json:"emergency_approval_id"`
	TenantID            string               `json:"tenant_id"`
	LegalEntityID       string               `json:"legal_entity_id"`
	WorkflowInstanceID  string               `json:"workflow_instance_id"`
	StageOrder          *int                 `json:"stage_order,omitempty"`
	ReviewCycle         *int                 `json:"review_cycle,omitempty"`
	BreakGlassSessionID string               `json:"break_glass_session_id"`
	WindowStart         time.Time            `json:"window_start"`
	WindowEnd           time.Time            `json:"window_end"`
	ReasonCode          string               `json:"reason_code"`
	IncidentRef         *string              `json:"incident_ref,omitempty"`
	Scope               *string              `json:"scope,omitempty"`
	MaxImpact           *string              `json:"max_impact,omitempty"`
	Conditions          []EmergencyCondition `json:"conditions"`
	ApprovedBy          string               `json:"approved_by"`
	ApprovedAt          time.Time            `json:"approved_at"`
	ReviewWorkItemID    *string              `json:"review_work_item_id,omitempty"`
	CreatedAt           time.Time            `json:"created_at"`
	UpdatedAt           time.Time            `json:"updated_at"`
	RowVersion          int                  `json:"row_version"`
}

type CreateEmergencyApprovalParams struct {
	WorkflowInstanceID  string
	BreakGlassSessionID string
	ReasonCode          string
	Rationale           string
	IncidentRef         *string
	Scope               *string
	MaxImpact           *string
	Conditions          []EmergencyCondition
	ActorPrincipalID    string
	// Authority is authorization-svc's grant through the break-glass session.
	Authority ActionAuthority
	Meta      CommandMeta
}

type ListEmergencyApprovalsFilter struct {
	TenantID            string
	WorkflowInstanceID  *string
	BreakGlassSessionID *string
	Limit               int
	Cursor              *PaginationCursor
}

var ErrEmergencyApprovalNotFound = errorString("emergency approval not found")
var ErrEmergencyNotAllowed = errorString("the workflow's definition does not allow emergency approval for these conditions")
var ErrActorCannotCompleteReview = errorString("the person who made an emergency approval cannot complete its review")
