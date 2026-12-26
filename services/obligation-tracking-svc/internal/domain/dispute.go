package domain

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Dispute case aggregate (migrations 000007 and 000008). A case is its own aggregate with its own state, linked to
// one obligation occurrence and the exact revision it was raised against. It never changes the obligation's
// fulfilment or breach state: DISPUTED is an overlay derived from an open case (DisputeOverlay). While a case is
// unresolved it denies the ordinary Complete, Waive, Supersede and final adverse breach commands on its scope
// (DisputeScope.Blocks); evidence, notices, mitigation, escalation, the due sweep and overdue reporting continue.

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
	// principal than the one who raised it. It is checked on the acting principal and on the subject identity, so a
	// delegate acting for the originator is refused too.
	ErrDisputeSegregationOfDuties = errors.New("the principal who raised the dispute may not review or resolve it")

	// ErrDisputeTargetClosed means the obligation is already closed (satisfied, waived or superseded). A challenge
	// is only taken against an ACTIVE, DUE, IN_PROGRESS or BREACHED occurrence; a controlled reopen or successor
	// case is not supported by this service.
	ErrDisputeTargetClosed = errors.New("the obligation is closed (satisfied, waived or superseded); a dispute can only be raised against an active, due, in-progress or breached obligation")

	// ErrDisputeNeedsReconciliation means a legacy case is flagged for reviewer reconciliation and cannot be
	// resolved or withdrawn until a reviewer has reconciled it.
	ErrDisputeNeedsReconciliation = errors.New("the case is flagged for reviewer reconciliation; reconcile it first")

	// ErrDisputeNotReconcilable means reconcile was called on a case that is not awaiting reconciliation.
	ErrDisputeNotReconcilable = errors.New("the case is not awaiting reconciliation")

	// ErrDisputeOverrideExists means the case already carries a deadline override.
	ErrDisputeOverrideExists = errors.New("the case already carries a deadline override")

	// ErrDisputeOverrideMismatch means the original_due_date the caller sent is not the obligation's current due date.
	ErrDisputeOverrideMismatch = errors.New("original_due_date is not the obligation's current due date")

	// ErrDisputeNotDecided means a successor decision was attempted on a case that carries no merits decision (it is not
	// RESOLVED: still open, or withdrawn, which decides nothing on the merits).
	ErrDisputeNotDecided = errors.New("only a RESOLVED case carries a decision that a successor decision can correct")

	// ErrDisputeResolutionScope means the resolution scope lies outside the disputed scope.
	ErrDisputeResolutionScope = errors.New("resolution_scope lies outside the disputed scope")
)

// DisputeBlocks is returned when an open case stops an ordinary command on its disputed scope. It matches
// ErrDisputeOpen so callers that tested for that keep working.
type DisputeBlocks struct {
	Command string
	Scope   DisputeScope
	CaseID  string
}

func (e DisputeBlocks) Error() string {
	return "an unresolved dispute case (" + e.CaseID + ", scope " + string(e.Scope) + ") blocks " + e.Command + " until it is resolved or withdrawn"
}

func (e DisputeBlocks) Is(target error) bool { return target == ErrDisputeOpen }

// DisputeScope names what a case disputes. It decides which ordinary commands the open case blocks (Blocks).
type DisputeScope string

const (
	ScopeObligation DisputeScope = "OBLIGATION"
	ScopeBreach     DisputeScope = "BREACH"
	ScopeFulfilment DisputeScope = "FULFILMENT"
	ScopeDueDate    DisputeScope = "DUE_DATE"
)

func (s DisputeScope) Valid() bool {
	switch s {
	case ScopeObligation, ScopeBreach, ScopeFulfilment, ScopeDueDate:
		return true
	}
	return false
}

// Ordinary commands an open case can block.
const (
	CmdComplete  = "Complete"
	CmdWaive     = "Waive"
	CmdSupersede = "Supersede"
	CmdBreach    = "RecordBreach"
)

// Blocks reports whether an unresolved case on this scope denies the ordinary command. Waive, Supersede and the
// final adverse breach adjudication are denied for every scope (each presupposes the disputed facts); Complete is
// denied only when the fulfilment itself is in question (OBLIGATION or FULFILMENT). Evidence, notices, mitigation,
// escalation, the due sweep and overdue reporting are never blocked.
func (s DisputeScope) Blocks(command string) bool {
	switch command {
	case CmdSupersede, CmdWaive, CmdBreach:
		return true
	case CmdComplete:
		return s == ScopeObligation || s == ScopeFulfilment
	}
	return false
}

// BlockedCommands lists what this scope denies.
func (s DisputeScope) BlockedCommands() []string {
	out := []string{}
	for _, c := range []string{CmdComplete, CmdWaive, CmdSupersede, CmdBreach} {
		if s.Blocks(c) {
			out = append(out, c)
		}
	}
	return out
}

// OutcomeCode is how a case was decided.
type OutcomeCode string

const (
	OutcomeUpheld          OutcomeCode = "UPHELD"
	OutcomeRejected        OutcomeCode = "REJECTED"
	OutcomePartiallyUpheld OutcomeCode = "PARTIALLY_UPHELD"
	OutcomeSettled         OutcomeCode = "SETTLED"
	OutcomeWithdrawn       OutcomeCode = "WITHDRAWN"
)

// Valid reports whether o is one of the five controlled codes. Anything else (free text, another case, padding) is not.
func (o OutcomeCode) Valid() bool {
	return o.MeritsOutcome() || o == OutcomeWithdrawn
}

// MeritsOutcome reports whether o decides the merits. Only these may close a case as RESOLVED. WITHDRAWN is the
// outcome of a withdrawn case: no merits decision, terminal withdrawal only.
func (o OutcomeCode) MeritsOutcome() bool {
	switch o {
	case OutcomeUpheld, OutcomeRejected, OutcomePartiallyUpheld, OutcomeSettled:
		return true
	}
	return false
}

// RequiresRemedy reports whether the outcome grants something that needs a separately authorised remedy command (or,
// for SETTLED, the settlement instrument) to be referenced. REJECTED leaves the original obligation facts as they are.
func (o OutcomeCode) RequiresRemedy() bool { return o.MeritsOutcome() && o != OutcomeRejected }

// CodedFact is an invalid request with a stable reason code (L12). It is handled like InvalidFact (400) but the
// response carries Code instead of the generic invalid_request.
type CodedFact struct{ Code, Msg string }

func (e CodedFact) Error() string { return e.Msg }

// Stable reason codes of the decision rules.
const (
	ReasonRemedyReferenceRequired = "remedy_reference_required"
	ReasonRejectionReasonRequired = "rejection_reason_required"
)

// Remedy states (L12). ORDERED means the decision named a remedy command (or settlement instrument); the dispute case
// never applies a remedy. FULFILMENT_NOT_RECORDED is stated explicitly: this service has no command that records
// fulfilment yet, so it never reports a remedy as FULFILLED.
const (
	RemedyNotRequired = "NOT_REQUIRED"
	RemedyOrdered     = "ORDERED"
	RemedyNone        = "NONE" // not decided yet
)

type DisputeStatus string

const (
	DisputeOpen      DisputeStatus = "OPEN"
	DisputeInReview  DisputeStatus = "IN_REVIEW"
	DisputeEscalated DisputeStatus = "ESCALATED"
	DisputeResolved  DisputeStatus = "RESOLVED"
	DisputeWithdrawn DisputeStatus = "WITHDRAWN"
)

// IsOpen reports whether the dispute still holds its obligation.
func (s DisputeStatus) IsOpen() bool {
	return s == DisputeOpen || s == DisputeInReview || s == DisputeEscalated
}

// CaseState is the directive's lifecycle name for a stored status. Since migration 000010 the stored names are the
// directive's names; it is kept so the case_state field of existing clients keeps working.
func (s DisputeStatus) CaseState() string { return string(s) }

// CanTransition is the lifecycle: OPEN -> IN_REVIEW -> ESCALATED (optional) -> RESOLVED | WITHDRAWN, and OPEN or
// IN_REVIEW may also be withdrawn. Nothing leaves RESOLVED or WITHDRAWN, nothing moves backwards and nothing skips a
// state. The database guard trigger enforces the same matrix.
func CanTransition(from, to DisputeStatus) bool {
	switch from {
	case DisputeOpen:
		return to == DisputeInReview || to == DisputeWithdrawn
	case DisputeInReview:
		return to == DisputeEscalated || to == DisputeResolved || to == DisputeWithdrawn
	case DisputeEscalated:
		return to == DisputeResolved || to == DisputeWithdrawn
	}
	return false
}

// LegacyStatusName maps a name written before migration 000010 (history rows are append-only and keep it) to the
// directive's name. Other values are returned unchanged.
func LegacyStatusName(s string) string {
	switch s {
	case "RAISED":
		return string(DisputeOpen)
	case "UNDER_REVIEW":
		return string(DisputeInReview)
	}
	return s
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
	// EscalationUrgent is true when the case reached ESCALATED through the controlled expedited route (D4) and not through
	// review. It is set once and never changes.
	EscalationUrgent bool       `json:"escalation_urgent"`
	ResolvedBy       *string    `json:"resolved_by,omitempty"`
	ResolvedAt       *time.Time `json:"resolved_at,omitempty"`
	Resolution       *string    `json:"resolution,omitempty"`
	WithdrawnBy      *string    `json:"withdrawn_by,omitempty"`
	WithdrawnAt      *time.Time `json:"withdrawn_at,omitempty"`
	WithdrawalReason *string    `json:"withdrawal_reason,omitempty"`
	UpdatedAt        time.Time  `json:"updated_at"`
	// RowVersion is the dispute's optimistic-concurrency token (1 on creation, +1 per change).
	RowVersion int64 `json:"row_version"`

	// CaseState is Status under the directive's names. Derived.
	CaseState string `json:"case_state"`
	// ObligationRevision is the obligation row_version the case was raised against; nil for cases that pre-date it.
	ObligationRevision      *int64  `json:"obligation_revision,omitempty"`
	ObligationStatusAtRaise *string `json:"obligation_status_at_raise,omitempty"`
	// BreachSnapshot preserves the breach fact (breached_at, breached_by, breach_note, due_date) as it stood when a
	// BREACHED occurrence was challenged. A case never changes the obligation's own breach fields.
	BreachSnapshot    json.RawMessage `json:"breach_snapshot,omitempty"`
	DisputedScope     DisputeScope    `json:"disputed_scope"`
	OriginatorSubject *string         `json:"originator_subject,omitempty"`
	ReviewerID        *string         `json:"reviewer_id,omitempty"`
	ReviewerSubject   *string         `json:"reviewer_subject,omitempty"`
	ResolvedSubject   *string         `json:"resolved_subject,omitempty"`
	OutcomeCode       *OutcomeCode    `json:"outcome_code,omitempty"`
	ResolutionScope   *DisputeScope   `json:"resolution_scope,omitempty"`
	PolicyVersion     *string         `json:"policy_version,omitempty"`
	// RemedyCommandRefs only REFERENCE separate remedy commands (own authorisation, evidence and revision).
	// Resolving a case never applies a remedy.
	RemedyCommandRefs []string          `json:"remedy_command_refs"`
	DeadlineOverride  *DeadlineOverride `json:"deadline_override,omitempty"`

	// ScopeItems itemise what a PARTIALLY_UPHELD decision accepts. DecisionDate is when the adjudicator decided,
	// EffectiveDate when the decision takes effect; both are dates the adjudicator states, never derived.
	ScopeItems             []ScopeItem `json:"scope_items"`
	ResolutionEvidenceRefs []string    `json:"resolution_evidence_refs"`
	DecisionDate           *string     `json:"decision_date,omitempty"`
	EffectiveDate          *string     `json:"effective_date,omitempty"`
	// DecisionModel is 1 for a case decided before migration 000010 (its decision facts are whatever was recorded then)
	// and 2 for one decided under the Q8 rules.
	DecisionModel int `json:"decision_model"`

	// RemedyState is derived: NONE (undecided), NOT_REQUIRED (REJECTED, WITHDRAWN) or ORDERED (the decision references a
	// remedy). Ordered is not fulfilled: RemedyFulfilment is NOT_RECORDED until a fulfilment is recorded (PARTIALLY_RECORDED or RECORDED).
	RemedyState      string `json:"remedy_state"`
	RemedyFulfilment string `json:"remedy_fulfilment"`
	// WithdrawalLegalHoldCheck is what retention-registry-svc (the hold authority) answered when the case was withdrawn:
	// HELD or NOT_HELD (the withdrawal proceeded: a hold preserves evidence and is not a bar), or UNAVAILABLE / NOT_CONFIGURED
	// (the withdrawal completed only through an approved withdrawal review by a different authorised person). NOT_CONNECTED is
	// the legacy value of a withdrawal recorded before migration 000017 (or before 000016): no hold was consulted. It never
	// reads CLEAR and a failed lookup is never NOT_HELD.
	WithdrawalLegalHoldCheck string `json:"withdrawal_legal_hold_check,omitempty"`
	// RemedyFulfilments are the recorded fulfilments of the ordered remedy (D5), oldest first; RemedyFulfilment summarises them.
	// They are claims with UNVERIFIED evidence; the remedy ordered on the decision is never rewritten by them.
	RemedyFulfilments []RemedyFulfilment `json:"remedy_fulfilments"`

	LegacyOrigin         bool       `json:"legacy_origin"`
	ReconciliationStatus string     `json:"reconciliation_status"`
	ReconciliationNote   *string    `json:"reconciliation_note,omitempty"`
	ReconciledBy         *string    `json:"reconciled_by,omitempty"`
	ReconciledAt         *time.Time `json:"reconciled_at,omitempty"`
}

// DeadlineOverride is the recorded, authorised exception to a due date. It lives on the case only: no deadline is
// tolled or paused automatically and the obligation's due_date is not rewritten.
type DeadlineOverride struct {
	OriginalDueDate string    `json:"original_due_date"`
	RevisedDueDate  string    `json:"revised_due_date"`
	Authority       string    `json:"authority_reference"`
	EvidenceRefs    []string  `json:"evidence_refs"`
	By              string    `json:"overridden_by"`
	At              time.Time `json:"overridden_at"`
}

// DisputeOverlay is how an open case shows on the obligation. DISPUTED is derived from it, never stored as a
// terminal flag that could contradict the case.
type DisputeOverlay struct {
	CaseID                 string            `json:"case_id"`
	CaseState              string            `json:"case_state"`
	DisputedScope          DisputeScope      `json:"disputed_scope"`
	RaisedAt               time.Time         `json:"raised_at"`
	ObligationRevision     *int64            `json:"obligation_revision,omitempty"`
	BreachChallengePending bool              `json:"breach_challenge_pending"`
	ReconciliationStatus   string            `json:"reconciliation_status"`
	DeadlineOverride       *DeadlineOverride `json:"deadline_override,omitempty"`
	// BlockedCommands lists the ordinary commands this case currently denies.
	BlockedCommands []string `json:"blocked_commands"`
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

// ScopeItem is one disputed issue a PARTIALLY_UPHELD decision accepts, with its reason.
type ScopeItem struct {
	Issue  string `json:"issue"`
	Reason string `json:"reason"`
}

// SuccessorDecision is a versioned correction of a finalised decision. Version 1 supersedes the decision recorded on the
// case (version 0); version n supersedes n-1. Rows are append-only: nothing earlier is edited or removed.
type SuccessorDecision struct {
	SuccessorVersion   int          `json:"successor_version"`
	SupersedesVersion  int          `json:"supersedes_version"`
	OutcomeCode        OutcomeCode  `json:"outcome_code"`
	Reason             string       `json:"reason"`
	ResolutionScope    DisputeScope `json:"resolution_scope"`
	ScopeItems         []ScopeItem  `json:"scope_items"`
	EvidenceRefs       []string     `json:"evidence_refs"`
	AdjudicatorID      string       `json:"adjudicator_id"`
	AdjudicatorSubject string       `json:"adjudicator_subject"`
	PolicyVersion      string       `json:"policy_version"`
	DecisionDate       string       `json:"decision_date"`
	EffectiveDate      string       `json:"effective_date"`
	RemedyCommandRefs  []string     `json:"remedy_command_refs"`
	CorrelationID      string       `json:"correlation_id,omitempty"`
	RecordedAt         time.Time    `json:"recorded_at"`
}

// DisputeDetail is a dispute with its history and any successor decisions, oldest first.
type DisputeDetail struct {
	Dispute
	History    []DisputeEvent      `json:"history"`
	Successors []SuccessorDecision `json:"successor_decisions"`
	// WithdrawalReviews are the queued or decided withdrawal reviews (B9), oldest first.
	WithdrawalReviews []WithdrawalReview `json:"withdrawal_reviews"`
	// QuarantineReconciliations are the supervised reconciliation proposals of a quarantined case, oldest first (migration
	// 000012). Absent for a case that was never quarantined.
	QuarantineReconciliations []QuarantineReconciliation `json:"quarantine_reconciliations,omitempty"`
}

type RaiseDisputeRequest struct {
	// DisputedScope defaults to BREACH for a BREACHED obligation and OBLIGATION otherwise.
	DisputedScope        DisputeScope `json:"disputed_scope,omitempty"`
	RaisedBy             string       `json:"raised_by,omitempty"`
	Reason               string       `json:"reason"`
	CounterpartyPosition string       `json:"counterparty_position,omitempty"`
	EvidenceRefs         []string     `json:"evidence_refs"`
}

type StartDisputeReviewRequest struct {
	ReviewedBy string `json:"reviewed_by,omitempty"`
	Note       string `json:"note,omitempty"`
}

type ResolveDisputeRequest struct {
	ResolvedBy string `json:"resolved_by,omitempty"`
	// Resolution is the reason for the decision.
	Resolution   string      `json:"resolution"`
	OutcomeCode  OutcomeCode `json:"outcome_code"`
	EvidenceRefs []string    `json:"evidence_refs"`
	// PolicyVersion is the version of the dispute policy the decision was taken under.
	PolicyVersion string `json:"policy_version"`
	// ResolutionScope defaults to the case's disputed scope; it must lie within it.
	ResolutionScope DisputeScope `json:"resolution_scope,omitempty"`
	// RemedyCommandRefs name the remedy commands (or, for SETTLED, the settlement instrument) issued separately; they are
	// recorded, never applied. Mandatory unless the outcome is REJECTED.
	RemedyCommandRefs []string `json:"remedy_command_refs,omitempty"`
	// ScopeItems itemise a PARTIALLY_UPHELD decision (mandatory there, refused for any other outcome).
	ScopeItems []ScopeItem `json:"scope_items,omitempty"`
	// DecisionDate and EffectiveDate are YYYY-MM-DD, both mandatory. The decision date may not be in the future.
	DecisionDate  string `json:"decision_date"`
	EffectiveDate string `json:"effective_date"`
}

// SuccessorDecisionRequest records a correction of a finalised decision as a new version. It carries the full decision
// again (a successor stands on its own) plus the version it supersedes: 0 for the decision on the case, otherwise the
// latest successor_version. A stale value is 409 version_conflict.
type SuccessorDecisionRequest struct {
	DecidedBy         string       `json:"decided_by,omitempty"`
	SupersedesVersion *int         `json:"supersedes_version"`
	OutcomeCode       OutcomeCode  `json:"outcome_code"`
	Reason            string       `json:"reason"`
	ResolutionScope   DisputeScope `json:"resolution_scope,omitempty"`
	ScopeItems        []ScopeItem  `json:"scope_items,omitempty"`
	EvidenceRefs      []string     `json:"evidence_refs"`
	PolicyVersion     string       `json:"policy_version"`
	DecisionDate      string       `json:"decision_date"`
	EffectiveDate     string       `json:"effective_date"`
	RemedyCommandRefs []string     `json:"remedy_command_refs,omitempty"`
}

// DeadlineOverrideRequest records an authorised deadline exception on an open case.
type DeadlineOverrideRequest struct {
	OverriddenBy string `json:"overridden_by,omitempty"`
	// OriginalDueDate is optional; when sent it must equal the obligation's current due date, which is what is stored.
	OriginalDueDate    string   `json:"original_due_date,omitempty"`
	RevisedDueDate     string   `json:"revised_due_date"`
	AuthorityReference string   `json:"authority_reference"`
	EvidenceRefs       []string `json:"evidence_refs"`
}

// ReconcileDisputeRequest is a reviewer's reconciliation of a legacy case. UnderlyingStatus is required when the
// obligation still carries the legacy terminal DISPUTED status (the status before it was never recorded, so the
// reviewer states it); it is one of ACTIVE, DUE, IN_PROGRESS, BREACHED.
type ReconcileDisputeRequest struct {
	ReconciledBy     string   `json:"reconciled_by,omitempty"`
	UnderlyingStatus string   `json:"underlying_status,omitempty"`
	Note             string   `json:"note"`
	EvidenceRefs     []string `json:"evidence_refs"`
}

type EscalateDisputeRequest struct {
	EscalatedBy      string `json:"escalated_by,omitempty"`
	EscalationReason string `json:"escalation_reason"`
}

type WithdrawDisputeRequest struct {
	WithdrawnBy      string `json:"withdrawn_by,omitempty"`
	WithdrawalReason string `json:"withdrawal_reason"`
	// LegalHoldCheck is set by the handler from the hold authority, never read from the body. Empty means NOT_CONFIGURED.
	LegalHoldCheck string `json:"-"`
}

// Legal-hold check results recorded on a withdrawal.
const (
	HoldCheckHeld          = "HELD"
	HoldCheckNotHeld       = "NOT_HELD"
	HoldCheckUnavailable   = "UNAVAILABLE"
	HoldCheckNotConfigured = "NOT_CONFIGURED"
	// HoldCheckNotConnected is the legacy value recorded before migration 000017; it is still readable but never written anew.
	HoldCheckNotConnected = "NOT_CONNECTED"
)

// ValidHoldCheck reports whether v is a value that may be stored.
func ValidHoldCheck(v string) bool {
	switch v {
	case HoldCheckHeld, HoldCheckNotHeld, HoldCheckUnavailable, HoldCheckNotConfigured, HoldCheckNotConnected:
		return true
	}
	return false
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
	r.DisputedScope = DisputeScope(strings.ToUpper(strings.TrimSpace(string(r.DisputedScope))))
	if r.DisputedScope != "" && !r.DisputedScope.Valid() {
		return InvalidFact("disputed_scope must be one of OBLIGATION, BREACH, FULFILMENT, DUE_DATE")
	}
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

// DeriveRemedyState sets RemedyState and RemedyFulfilment from the recorded decision.
func (d *Dispute) DeriveRemedyState() {
	d.RemedyFulfilment = FulfilmentNotRecorded
	if d.RemedyFulfilments == nil {
		d.RemedyFulfilments = []RemedyFulfilment{}
	}
	if d.Status == DisputeWithdrawn && d.WithdrawalLegalHoldCheck == "" {
		d.WithdrawalLegalHoldCheck = HoldCheckNotConnected
	}
	switch {
	case d.OutcomeCode == nil:
		d.RemedyState = RemedyNone
	case d.OutcomeCode.RequiresRemedy() && len(d.RemedyCommandRefs) > 0:
		d.RemedyState = RemedyOrdered
	default:
		d.RemedyState = RemedyNotRequired
	}
}

func (r *ResolveDisputeRequest) Validate() error {
	r.Resolution, r.PolicyVersion = strings.TrimSpace(r.Resolution), strings.TrimSpace(r.PolicyVersion)
	r.DecisionDate, r.EffectiveDate = strings.TrimSpace(r.DecisionDate), strings.TrimSpace(r.EffectiveDate)
	r.EvidenceRefs, r.RemedyCommandRefs, r.ScopeItems = cleanRefs(r.EvidenceRefs), cleanRefs(r.RemedyCommandRefs), cleanItems(r.ScopeItems)
	r.ResolutionScope = DisputeScope(strings.ToUpper(strings.TrimSpace(string(r.ResolutionScope))))
	if r.Resolution == "" {
		if r.OutcomeCode == OutcomeRejected {
			return CodedFact{ReasonRejectionReasonRequired, "resolution (the reason for rejecting the dispute) is required"}
		}
		return InvalidFact("resolution (the reason) is required")
	}
	if err := validateDecision(r.OutcomeCode, r.PolicyVersion, r.DecisionDate, r.EffectiveDate, r.ResolutionScope, r.ScopeItems, r.RemedyCommandRefs); err != nil {
		return err
	}
	if len(r.EvidenceRefs) == 0 {
		return ErrEvidenceRequired
	}
	return nil
}

// validateDecision is the part of a decision that a resolution and a successor decision share. The outcome is matched
// exactly against the controlled taxonomy: there is no case folding, trimming or free text. WITHDRAWN is not a merits
// outcome and is refused here; a case is withdrawn by the withdraw command.
func validateDecision(outcome OutcomeCode, policyVersion, decisionDate, effectiveDate string, scope DisputeScope, items []ScopeItem, remedy []string) error {
	if outcome == OutcomeWithdrawn {
		return InvalidFact("outcome_code WITHDRAWN is not a merits outcome and cannot resolve a case; withdraw the case instead")
	}
	if !outcome.MeritsOutcome() {
		return InvalidFact("outcome_code must be exactly one of UPHELD, REJECTED, PARTIALLY_UPHELD, SETTLED")
	}
	if policyVersion == "" {
		return InvalidFact("policy_version (the rule version the decision was taken under) is required")
	}
	if scope != "" && !scope.Valid() {
		return InvalidFact("resolution_scope must be one of OBLIGATION, BREACH, FULFILMENT, DUE_DATE")
	}
	dd, err := time.Parse(DateLayout, decisionDate)
	if err != nil {
		return InvalidFact("decision_date is required as YYYY-MM-DD")
	}
	if _, err := time.Parse(DateLayout, effectiveDate); err != nil {
		return InvalidFact("effective_date is required as YYYY-MM-DD")
	}
	if dd.After(time.Now().UTC().Truncate(24 * time.Hour)) {
		return InvalidFact("decision_date may not be in the future")
	}
	if outcome == OutcomePartiallyUpheld {
		if len(items) == 0 {
			return InvalidFact("scope_items are required for PARTIALLY_UPHELD: itemise each accepted issue and the reason")
		}
	} else if len(items) > 0 {
		return InvalidFact("scope_items apply only to PARTIALLY_UPHELD")
	}
	for _, it := range items {
		if strings.TrimSpace(it.Issue) == "" || strings.TrimSpace(it.Reason) == "" {
			return InvalidFact("every scope item needs an issue and a reason")
		}
	}
	if outcome.RequiresRemedy() && len(remedy) == 0 {
		return CodedFact{ReasonRemedyReferenceRequired, "remedy_command_refs are required for " + string(outcome) + " (a separate remedy command, or the settlement instrument); REJECTED needs none"}
	}
	return nil
}

func cleanItems(in []ScopeItem) []ScopeItem {
	out := []ScopeItem{}
	for _, it := range in {
		out = append(out, ScopeItem{Issue: strings.TrimSpace(it.Issue), Reason: strings.TrimSpace(it.Reason)})
	}
	return out
}

func (r *SuccessorDecisionRequest) Validate() error {
	r.Reason, r.PolicyVersion = strings.TrimSpace(r.Reason), strings.TrimSpace(r.PolicyVersion)
	r.DecisionDate, r.EffectiveDate = strings.TrimSpace(r.DecisionDate), strings.TrimSpace(r.EffectiveDate)
	r.EvidenceRefs, r.RemedyCommandRefs, r.ScopeItems = cleanRefs(r.EvidenceRefs), cleanRefs(r.RemedyCommandRefs), cleanItems(r.ScopeItems)
	r.ResolutionScope = DisputeScope(strings.ToUpper(strings.TrimSpace(string(r.ResolutionScope))))
	if r.SupersedesVersion == nil || *r.SupersedesVersion < 0 {
		return InvalidFact("supersedes_version is required: 0 for the decision on the case, otherwise the latest successor_version")
	}
	if r.Reason == "" {
		return InvalidFact("reason is required")
	}
	if err := validateDecision(r.OutcomeCode, r.PolicyVersion, r.DecisionDate, r.EffectiveDate, r.ResolutionScope, r.ScopeItems, r.RemedyCommandRefs); err != nil {
		return err
	}
	if len(r.EvidenceRefs) == 0 {
		return ErrEvidenceRequired
	}
	return nil
}

func (r *DeadlineOverrideRequest) Validate() error {
	r.AuthorityReference, r.OriginalDueDate, r.RevisedDueDate = strings.TrimSpace(r.AuthorityReference), strings.TrimSpace(r.OriginalDueDate), strings.TrimSpace(r.RevisedDueDate)
	r.EvidenceRefs = cleanRefs(r.EvidenceRefs)
	if _, err := time.Parse(DateLayout, r.RevisedDueDate); err != nil {
		return InvalidFact("revised_due_date is required as YYYY-MM-DD")
	}
	if r.OriginalDueDate != "" {
		if _, err := time.Parse(DateLayout, r.OriginalDueDate); err != nil {
			return InvalidFact("original_due_date must be YYYY-MM-DD")
		}
	}
	if r.AuthorityReference == "" {
		return InvalidFact("authority_reference is required")
	}
	if len(r.EvidenceRefs) == 0 {
		return ErrEvidenceRequired
	}
	return nil
}

func (r *ReconcileDisputeRequest) Validate() error {
	r.Note, r.UnderlyingStatus = strings.TrimSpace(r.Note), strings.ToUpper(strings.TrimSpace(r.UnderlyingStatus))
	r.EvidenceRefs = cleanRefs(r.EvidenceRefs)
	switch r.UnderlyingStatus {
	case "", "ACTIVE", "DUE", "IN_PROGRESS", "BREACHED":
	default:
		return InvalidFact("underlying_status must be one of ACTIVE, DUE, IN_PROGRESS, BREACHED")
	}
	if r.Note == "" {
		return InvalidFact("note is required")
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
