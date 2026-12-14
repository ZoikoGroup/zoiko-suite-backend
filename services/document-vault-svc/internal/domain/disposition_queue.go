package domain

import "time"

// Disposition queue read model (Retention & Holds console, "Disposition queue").
//
// In this service a record's disposition lifecycle IS its retention state (see
// CreateDispositionCandidate), and it stops at APPROVED_FOR_DISPOSITION: execution is
// not built (README: OD-S03 / OD-S05 NEEDS CLARIFICATION). The queue therefore never
// reports EXECUTING, PARTIAL, FAILED or VERIFIED_COMPLETE; ExecutionState says so
// instead of leaving the console to guess.

// Queue states, a subset of the console's. Each is derived from the retention state and
// the active legal-hold targets; none is stored.
const (
	QueueNotDue            = "NOT_DUE"
	QueueEligibleForReview = "ELIGIBLE_FOR_REVIEW"
	QueueReviewRequired    = "REVIEW_REQUIRED"
	QueueBlocked           = "BLOCKED"
	// QueueApproved is APPROVED_FOR_DISPOSITION: approved, with nothing built to carry it
	// out. It is not "authorized" in the console's sense (no time-limited manifest exists).
	QueueApproved = "APPROVED"
)

// ExecutionNotAvailable is the only execution state this service can report.
const ExecutionNotAvailable = "NOT_AVAILABLE"

// DispositionBlocker is one reason a record cannot proceed.
type DispositionBlocker struct {
	Type   string `json:"type"` // LEGAL_HOLD
	HoldID string `json:"hold_id"`
}

// DispositionQueueEntry is one row of the queue.
type DispositionQueueEntry struct {
	RetentionStateID       string               `json:"retention_state_id"`
	RecordID               string               `json:"record_id"`
	RetentionRuleVersionID string               `json:"retention_rule_version_id"`
	RetentionState         RetentionState       `json:"retention_state"`
	QueueState             string               `json:"queue_state"`
	TriggerDate            *time.Time           `json:"trigger_date"`
	DueAt                  *time.Time           `json:"due_at"`
	Blockers               []DispositionBlocker `json:"blockers"`
	ApprovedBy             *string              `json:"approved_for_disposition_by_principal_id"`
	ApprovedAt             *time.Time           `json:"approved_for_disposition_at"`
	DispositionApprovalRef *string              `json:"disposition_approval_ref"`
	ExecutionState         string               `json:"execution_state"`
	CreatedAt              time.Time            `json:"created_at"`
}

// DispositionQueueFilter selects queue rows. Zero values mean "no filter".
type DispositionQueueFilter struct {
	QueueState     string
	Limit          int
	AfterCreatedAt *time.Time
	AfterStateID   string
}

// DispositionQueuePage is one page plus the next cursor, empty when none.
type DispositionQueuePage struct {
	Data       []DispositionQueueEntry `json:"data"`
	NextCursor string                  `json:"next_cursor,omitempty"`
}

// DispositionQueueSummary counts the tenant's retention states by queue state.
type DispositionQueueSummary struct {
	AsOf           time.Time      `json:"as_of"`
	Total          int            `json:"total"`
	ByQueueState   map[string]int `json:"by_queue_state"`
	ExecutionState string         `json:"execution_state"`
	ExecutionNote  string         `json:"execution_note"`
}

// ComputeQueueState derives the queue state. A record under an applied legal hold is
// BLOCKED once it has reached DUE or beyond; before that it is NOT_DUE (the hold is still
// listed as a blocker).
func ComputeQueueState(state RetentionState, blocked bool) string {
	switch state {
	case RetentionDue:
		if blocked {
			return QueueBlocked
		}
		return QueueEligibleForReview
	case RetentionReviewRequired:
		if blocked {
			return QueueBlocked
		}
		return QueueReviewRequired
	case RetentionApprovedForDisposition:
		if blocked {
			return QueueBlocked
		}
		return QueueApproved
	default:
		return QueueNotDue
	}
}
