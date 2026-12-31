package domain

import (
	"errors"
	"strings"
	"time"
)

// Directive ZS-LEG-DEC-083 items B9 (withdrawal review), D4 (controlled expedited escalation) and D5 (remedy ordered
// versus fulfilled). Migration 000017.

var (
	// ErrWithdrawalNeedsReview means the legal hold source did not answer (UNAVAILABLE) or is not configured
	// (NOT_CONFIGURED), so the withdrawal cannot complete immediately: it is queued as a withdrawal review.
	ErrWithdrawalNeedsReview = errors.New("the legal hold source is unavailable or not configured: the withdrawal needs review by a different authorised person")

	// ErrWithdrawalReviewPending means a withdrawal review is already queued for the dispute.
	ErrWithdrawalReviewPending = errors.New("a withdrawal review is already pending for this dispute")

	ErrWithdrawalReviewNotFound   = errors.New("withdrawal review not found")
	ErrWithdrawalReviewNotPending = errors.New("the withdrawal review is already decided")

	// ErrWithdrawalReviewVoided means the review was voided because its dispute case was resolved first (Q6): it is moot and
	// can no longer be decided.
	ErrWithdrawalReviewVoided = errors.New("the withdrawal review was voided because the dispute case was resolved before it was decided")

	// ErrRemedyNotOrdered means the case is not RESOLVED with an ordered remedy, or the remedy reference is not one the
	// decision ordered.
	ErrRemedyNotOrdered = errors.New("the case has no ordered remedy with that remedy_ref")

	// ErrIdempotencyKeyReused means the same idempotency key was used for a different fulfilment record.
	ErrIdempotencyKeyReused = errors.New("the idempotency key was already used for a different remedy fulfilment record")

	// ErrIdempotencyKeyRequired means no Idempotency-Key was supplied for a fulfilment record.
	ErrIdempotencyKeyRequired = errors.New("an Idempotency-Key is required to record a remedy fulfilment")
)

// Stable reason codes of these commands.
const (
	ReasonUrgentEscalationReasonRequired = "urgent_escalation_reason_required"
	ReasonFulfilmentEvidenceRequired     = "fulfilment_evidence_required"
	ReasonRemedyRefRequired              = "remedy_ref_required"
	ReasonWithdrawalReviewNoteRequired   = "withdrawal_review_note_required"
)

// Withdrawal review states.
const (
	WithdrawalReviewPending  = "PENDING"
	WithdrawalReviewApproved = "APPROVED"
	WithdrawalReviewDeclined = "DECLINED"
	// WithdrawalReviewVoided is terminal: the dispute was resolved while the review was pending (Q6).
	WithdrawalReviewVoided = "VOIDED"
)

// VoidReasonDisputeResolvedBeforeReview is the fixed machine reason recorded on a voided withdrawal review.
const VoidReasonDisputeResolvedBeforeReview = "DISPUTE_RESOLVED_BEFORE_REVIEW"

// HoldCheckNeedsReview reports whether a hold-check answer means the withdrawal must be reviewed instead of completing:
// UNAVAILABLE, NOT_CONFIGURED, and the legacy NOT_CONNECTED or an empty answer (all read as "no answer from a hold source").
// HELD and NOT_HELD let the withdrawal proceed: a hold preserves evidence and is not a bar.
func HoldCheckNeedsReview(v string) bool {
	switch v {
	case HoldCheckHeld, HoldCheckNotHeld:
		return false
	}
	return true
}

// WithdrawalReview is the queued request that a withdrawal be completed although the legal hold source could not answer.
// It is decided by a different authorised person than the one who raised the case. The dispute stays open (with its clock,
// its mitigation and notice routes) until it is approved; declining leaves the case open and unchanged.
type WithdrawalReview struct {
	ReviewID              string     `json:"review_id"`
	TenantID              string     `json:"tenant_id"`
	DisputeID             string     `json:"dispute_id"`
	ObligationID          string     `json:"obligation_id"`
	LegalEntityID         string     `json:"legal_entity_id"`
	Status                string     `json:"status"`
	WithdrawalReason      string     `json:"withdrawal_reason"`
	HoldCheckAtRequest    string     `json:"hold_check_at_request"`
	RequestedBy           string     `json:"requested_by"`
	RequestedAt           time.Time  `json:"requested_at"`
	DecidedBy             *string    `json:"decided_by,omitempty"`
	DecidedAt             *time.Time `json:"decided_at,omitempty"`
	DecisionNote          *string    `json:"decision_note,omitempty"`
	HoldCheckAtDecision   *string    `json:"hold_check_at_decision,omitempty"`
	VoidedAt              *time.Time `json:"voided_at,omitempty"`
	VoidReasonCode        *string    `json:"void_reason_code,omitempty"`
	VoidOutcomeCode       *string    `json:"void_outcome_code,omitempty"`
	RowVersion            int64      `json:"row_version"`
	DisputeRowVersion     int64      `json:"dispute_row_version,omitempty"`
	WithdrawalCompleted   bool       `json:"withdrawal_completed"`
	PreservationStatement string     `json:"preservation,omitempty"`
}

// DecideWithdrawalReviewRequest approves or declines a queued withdrawal review. The note (the reason) is mandatory.
type DecideWithdrawalReviewRequest struct {
	DecidedBy string `json:"decided_by,omitempty"`
	Note      string `json:"note"`
	// HoldCheck is set by the handler from the hold authority at decision time, never read from the body.
	HoldCheck string `json:"-"`
}

func (r *DecideWithdrawalReviewRequest) Validate() error {
	if r.Note = strings.TrimSpace(r.Note); r.Note == "" {
		return CodedFact{ReasonWithdrawalReviewNoteRequired, "note (the reason for the decision) is required"}
	}
	return nil
}

// PreservationStatement is carried on withdrawal records: a withdrawal closes the case only.
const PreservationStatement = "evidence, notices and the underlying obligation (with its due date) are preserved; nothing is deleted or extinguished"

// CanTransitionUrgent is the one extra edge of the controlled expedited route: OPEN -> ESCALATED. Every other edge is
// CanTransition. The database guard enforces the same rule (it also needs the urgent flag and a reason).
func CanTransitionUrgent(from, to DisputeStatus) bool {
	if from == DisputeOpen && to == DisputeEscalated {
		return true
	}
	return CanTransition(from, to)
}

// UrgentEscalateDisputeRequest is the controlled expedited escalation of an urgent lawful case. It is not a bypass: it has
// its own action (OBLIGATION_DISPUTE_ESCALATE_URGENT), needs a mandatory reason, an actor independent of the case's raiser,
// and never changes the obligation, its due date or its clock, nor counts as fulfilment.
type UrgentEscalateDisputeRequest struct {
	EscalatedBy      string   `json:"escalated_by,omitempty"`
	EscalationReason string   `json:"escalation_reason"`
	EvidenceRefs     []string `json:"evidence_refs,omitempty"`
}

func (r *UrgentEscalateDisputeRequest) Validate() error {
	r.EvidenceRefs = cleanRefs(r.EvidenceRefs)
	if r.EscalationReason = strings.TrimSpace(r.EscalationReason); r.EscalationReason == "" {
		return CodedFact{ReasonUrgentEscalationReasonRequired, "escalation_reason (why this lawful case is urgent) is required"}
	}
	return nil
}

// Remedy fulfilment (D5). RemedyFulfilment on a case is NOT_RECORDED, PARTIALLY_RECORDED (some ordered remedy references
// have a record) or RECORDED (every ordered reference has one). A record says what the recorder states and which evidence
// they cite; it is UNVERIFIED (this service has no evidence verifier) and completes, tolls or reverses nothing.
const (
	FulfilmentNotRecorded       = "NOT_RECORDED"
	FulfilmentPartiallyRecorded = "PARTIALLY_RECORDED"
	FulfilmentRecorded          = "RECORDED"

	EvidenceUnverified = "UNVERIFIED"
)

// RemedyFulfilment is one recorded fulfilment of an ordered remedy. Append-only.
type RemedyFulfilment struct {
	FulfilmentID         string    `json:"fulfilment_id"`
	DisputeID            string    `json:"dispute_id"`
	RemedyRef            string    `json:"remedy_ref"`
	EvidenceRef          string    `json:"evidence_ref"`
	EvidenceVerification string    `json:"evidence_verification"`
	Note                 string    `json:"note,omitempty"`
	RecordedBy           string    `json:"recorded_by"`
	RecordedAt           time.Time `json:"recorded_at"`
	IdempotencyKey       string    `json:"idempotency_key"`
}

// RecordRemedyFulfilmentRequest records that an ordered remedy was carried out.
type RecordRemedyFulfilmentRequest struct {
	RecordedBy  string `json:"recorded_by,omitempty"`
	RemedyRef   string `json:"remedy_ref"`
	EvidenceRef string `json:"evidence_ref"`
	Note        string `json:"note,omitempty"`
	// IdempotencyKey is set by the handler from the Idempotency-Key header, never read from the body.
	IdempotencyKey string `json:"-"`
}

func (r *RecordRemedyFulfilmentRequest) Validate() error {
	r.RemedyRef, r.EvidenceRef, r.Note, r.IdempotencyKey = strings.TrimSpace(r.RemedyRef), strings.TrimSpace(r.EvidenceRef),
		strings.TrimSpace(r.Note), strings.TrimSpace(r.IdempotencyKey)
	if r.RemedyRef == "" {
		return CodedFact{ReasonRemedyRefRequired, "remedy_ref (the ordered remedy being fulfilled) is required"}
	}
	if r.EvidenceRef == "" {
		return CodedFact{ReasonFulfilmentEvidenceRequired, "evidence_ref (the evidence that the remedy was carried out) is required"}
	}
	if r.IdempotencyKey == "" {
		return ErrIdempotencyKeyRequired
	}
	return nil
}

// FulfilmentState derives RemedyFulfilment from the ordered remedy references of the effective decision and the records.
func FulfilmentState(ordered []string, recs []RemedyFulfilment) string {
	if len(recs) == 0 {
		return FulfilmentNotRecorded
	}
	have := map[string]bool{}
	for _, r := range recs {
		have[r.RemedyRef] = true
	}
	covered := 0
	for _, o := range ordered {
		if have[o] {
			covered++
		}
	}
	if len(ordered) > 0 && covered == len(ordered) {
		return FulfilmentRecorded
	}
	return FulfilmentPartiallyRecorded
}
