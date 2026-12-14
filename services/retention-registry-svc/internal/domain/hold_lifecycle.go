package domain

import (
	"strings"
	"time"
)

// Hold statuses (ZS-SVC-S-001 §5.5, Dashboard 26 §05).
//
// ACTIVE and RELEASE_PENDING are the two statuses that block disposal. A release
// that has been requested is not a release: protection continues until it is made.
const (
	HoldStatusDraft           = "DRAFT"
	HoldStatusApprovalPending = "APPROVAL_PENDING"
	HoldStatusActive          = "ACTIVE"
	HoldStatusReleasePending  = "RELEASE_PENDING"
	HoldStatusReleased        = "RELEASED"
	HoldStatusVoided          = "VOIDED"
)

// BlocksDisposal reports whether a hold in this status stops a record from being
// deleted, exported or migrated. Whatever asks "is this held?" must use this, never
// a comparison with a single status.
func BlocksDisposal(status string) bool {
	return status == HoldStatusActive || status == HoldStatusReleasePending
}

// BlockingStatusesSQL is BlocksDisposal as a SQL list, for queries.
const BlockingStatusesSQL = `('ACTIVE','RELEASE_PENDING')`

// Review states, derived from next_review_at and never stored. They describe
// metadata only: an overdue review does not change protection.
const (
	ReviewNotScheduled = "NOT_SCHEDULED"
	ReviewScheduled    = "SCHEDULED"
	ReviewDueSoon      = "DUE_SOON"
	ReviewOverdue      = "OVERDUE"
)

// ReviewDueWindow is how far ahead of a review date a hold counts as due soon.
const ReviewDueWindow = 14 * 24 * time.Hour

// ComputeReviewState derives the review state of a hold at now. It is empty for a
// hold that is not protecting, where a review means nothing.
func ComputeReviewState(h *LegalHold, now time.Time) string {
	if !BlocksDisposal(h.HoldStatus) {
		return ""
	}
	switch {
	case h.NextReviewAt == nil:
		return ReviewNotScheduled
	case h.NextReviewAt.Before(now):
		return ReviewOverdue
	case h.NextReviewAt.Before(now.Add(ReviewDueWindow)):
		return ReviewDueSoon
	default:
		return ReviewScheduled
	}
}

// Decorate fills the derived fields of a hold as read at now.
func (h *LegalHold) Decorate(now time.Time) {
	h.BlocksDisposition = BlocksDisposal(h.HoldStatus)
	h.ReviewState = ComputeReviewState(h, now)
}

// Review outcomes (Dashboard 26 §05 "Review outcome"). Recording one does not
// change the hold or its scope; it is the counsel decision that a later action
// follows.
const (
	ReviewOutcomeConfirm              = "CONFIRM"
	ReviewOutcomeExtend               = "EXTEND"
	ReviewOutcomeNarrow               = "NARROW"
	ReviewOutcomeReleaseRequested     = "RELEASE_REQUESTED"
	ReviewOutcomeLegalDecisionPending = "LEGAL_DECISION_PENDING"
)

// ValidReviewOutcome reports whether s is a recognised review outcome.
func ValidReviewOutcome(s string) bool {
	switch s {
	case ReviewOutcomeConfirm, ReviewOutcomeExtend, ReviewOutcomeNarrow,
		ReviewOutcomeReleaseRequested, ReviewOutcomeLegalDecisionPending:
		return true
	}
	return false
}

// HoldCommand is a lifecycle command applied through TransitionLegalHold.
type HoldCommand string

const (
	// CmdSubmit: DRAFT -> APPROVAL_PENDING.
	CmdSubmit HoldCommand = "SUBMIT"
	// CmdApprove: APPROVAL_PENDING -> ACTIVE, by someone other than the maker.
	CmdApprove HoldCommand = "APPROVE"
	// CmdVoid: DRAFT or APPROVAL_PENDING -> VOIDED. Never from a protecting hold.
	CmdVoid HoldCommand = "VOID"
	// CmdRequestRelease: ACTIVE -> RELEASE_PENDING. The hold keeps protecting.
	CmdRequestRelease HoldCommand = "REQUEST_RELEASE"
	// CmdRejectRelease: RELEASE_PENDING -> ACTIVE.
	CmdRejectRelease HoldCommand = "REJECT_RELEASE"
)

// TransitionInput is one lifecycle command.
type TransitionInput struct {
	ID             string
	CallerTenantID string
	Command        HoldCommand
	Actor          string
	// Reason is required for VOID and REQUEST_RELEASE, and optional otherwise.
	Reason string
	// ExpectedRevision, when set, must equal the hold's current revision.
	ExpectedRevision *int
}

// ReviewInput records a scheduled or ad-hoc review of a protecting hold.
type ReviewInput struct {
	ID             string
	CallerTenantID string
	Actor          string
	Outcome        string
	// Note is the counsel rationale and is required.
	Note string
	// NextReviewAt, when set, is the next review date. When nil the cadence
	// decides, and with no cadence the hold has no next review.
	NextReviewAt     *time.Time
	ExpectedRevision *int
}

// HoldEvent is one entry in a hold's append-only history.
type HoldEvent struct {
	EventID       string         `json:"event_id"`
	LegalHoldID   string         `json:"legal_hold_id"`
	EventType     string         `json:"event_type"`
	Actor         string         `json:"actor_principal_id"`
	Revision      int            `json:"revision"`
	Detail        map[string]any `json:"detail"`
	CorrelationID string         `json:"correlation_id,omitempty"`
	OccurredAt    time.Time      `json:"occurred_at"`
}

// HoldSummary is the register's counters, from one scoped read at AsOf. Each is a
// count of what exists; none is derived from another.
type HoldSummary struct {
	AsOf              time.Time `json:"as_of"`
	Active            int       `json:"active_holds"`
	ReleasePending    int       `json:"release_pending_holds"`
	Draft             int       `json:"draft_holds"`
	ApprovalPending   int       `json:"approval_pending_holds"`
	ReviewDueSoon     int       `json:"reviews_due_soon"`
	ReviewOverdue     int       `json:"reviews_overdue"`
	NoReviewScheduled int       `json:"protecting_holds_without_review_date"`
}

// Lifecycle errors.
var (
	// ErrHoldWrongState: the command does not apply to the hold's current status.
	ErrHoldWrongState = errorString("legal hold is not in a status this action applies to")
	// ErrHoldSelfDecision: segregation of duties. The maker of a hold cannot approve
	// its activation, and the requester of a release cannot make it.
	ErrHoldSelfDecision = errorString("the principal who made this request cannot decide it")
	// ErrHoldStaleRevision: the hold changed since the caller read it.
	ErrHoldStaleRevision = errorString("legal hold has changed since it was read")
	// ErrHoldReasonRequired: a command that needs a recorded reason was sent without one.
	ErrHoldReasonRequired = errorString("a reason is required")
)

// NormaliseText trims s and reports whether anything is left.
func NormaliseText(s string) (string, bool) {
	t := strings.TrimSpace(s)
	return t, t != ""
}
