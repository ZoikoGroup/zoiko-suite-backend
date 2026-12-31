package domain

import (
	"errors"
	"strings"
	"time"
)

// Supervised reconciliation of QUARANTINED dispute cases (CTO round-2 directive Q8: "correct through authorized, versioned
// successor remedy or supervised reconciliation"; migration 000012).
//
// Migration 000010 quarantined the rows the Q8 taxonomy cannot represent: a RESOLVED case recorded with outcome WITHDRAWN
// and a WITHDRAWN case recorded with a merits outcome. Nothing in the service could resolve them. A reconciliation is a
// maker-checker pair on a quarantined case: one reviewer PROPOSES the correct state/outcome mapping (with reason, evidence,
// decision and effective dates, rule version and the remedy refs the Q8 rules require), a different, independent principal
// APPROVES (or REJECTS) it. The original case row, its quarantine copy and the obligation are never rewritten: the
// reconciliation is its own record, and only an approval moves the case's reconciliation_status QUARANTINED -> RECONCILED.
// Nothing here tolls, waives, moves a deadline or changes the obligation; overdue and missed dates stay as observed.

var (
	// ErrDisputeNotQuarantined means a quarantine reconciliation was attempted on a case that is not QUARANTINED (never was,
	// or is already RECONCILED).
	ErrDisputeNotQuarantined = errors.New("the case is not quarantined")

	// ErrQuarantineReconciliationPending means the case already has a proposal waiting for approval.
	ErrQuarantineReconciliationPending = errors.New("the case already has a reconciliation proposal awaiting approval")

	// ErrQuarantineReconciliationNotFound means no such reconciliation exists for the case.
	ErrQuarantineReconciliationNotFound = errors.New("quarantine reconciliation not found")

	// ErrQuarantineReconciliationDecided means the proposal was already approved or rejected.
	ErrQuarantineReconciliationDecided = errors.New("the reconciliation proposal has already been decided")

	// ErrQuarantineMakerChecker is the independence rule: the approver must differ from the proposer and from the principal
	// who raised the case, checked on actor and subject identity.
	ErrQuarantineMakerChecker = errors.New("the reconciliation must be approved by a principal independent of the proposer and of the principal who raised the case")

	// ErrQuarantineProposerNotIndependent means the proposer is the principal who raised the case.
	ErrQuarantineProposerNotIndependent = errors.New("the principal who raised the dispute may not propose its reconciliation")

	// ErrQuarantineOriginalDecider means the approver (or rejecter) is the principal who originally decided the closed case
	// (resolved_by / resolved_subject / withdrawn_by) or who recorded a successor decision on it.
	ErrQuarantineOriginalDecider = errors.New("the reconciliation must be decided by a principal independent of the original decider of the closed case")

	// ErrQuarantineSuccessorConflict means the case has a recorded successor decision and the proposed mapping would ignore
	// or contradict it. Only a RESOLVED mapping with the outcome of the latest successor is consistent with it.
	ErrQuarantineSuccessorConflict = errors.New("the proposed reconciliation conflicts with the successor decision recorded on the case")
)

// ReconciliationStatus is the state of one reconciliation record.
type ReconciliationStatus string

const (
	ReconciliationProposed ReconciliationStatus = "PROPOSED"
	ReconciliationApproved ReconciliationStatus = "APPROVED"
	ReconciliationRejected ReconciliationStatus = "REJECTED"
)

// QuarantineReconciliation is one proposed (and later decided) mapping for a quarantined case. TargetState and OutcomeCode
// are the reconciled state and outcome; the case row keeps what it was recorded with.
type QuarantineReconciliation struct {
	ReconciliationID string               `json:"reconciliation_id"`
	DisputeID        string               `json:"dispute_id"`
	ObligationID     string               `json:"obligation_id"`
	LegalEntityID    string               `json:"legal_entity_id"`
	Status           ReconciliationStatus `json:"status"`
	// CaseStatusAtProposal and CaseOutcomeAtProposal are the quarantined facts the proposal answers.
	CaseStatusAtProposal  DisputeStatus `json:"case_status_at_proposal"`
	CaseOutcomeAtProposal *OutcomeCode  `json:"case_outcome_at_proposal,omitempty"`
	// CaseRowVersionAtProposal is the case row_version the proposer saw.
	CaseRowVersionAtProposal int64         `json:"case_row_version_at_proposal"`
	TargetState              DisputeStatus `json:"target_state"`
	OutcomeCode              OutcomeCode   `json:"outcome_code"`
	Reason                   string        `json:"reason"`
	ScopeItems               []ScopeItem   `json:"scope_items"`
	EvidenceRefs             []string      `json:"evidence_refs"`
	PolicyVersion            string        `json:"policy_version"`
	DecisionDate             string        `json:"decision_date"`
	EffectiveDate            string        `json:"effective_date"`
	RemedyCommandRefs        []string      `json:"remedy_command_refs"`
	ProposedBy               string        `json:"proposed_by"`
	ProposedSubject          string        `json:"proposed_subject"`
	ProposedAt               time.Time     `json:"proposed_at"`
	DecidedBy                *string       `json:"decided_by,omitempty"`
	DecidedSubject           *string       `json:"decided_subject,omitempty"`
	DecidedAt                *time.Time    `json:"decided_at,omitempty"`
	DecisionNote             *string       `json:"decision_note,omitempty"`
	CorrelationID            string        `json:"correlation_id,omitempty"`
	// CaseRowVersion is the case's row_version after the command that returned this record: send it as expected_version
	// on the next command (an approval moves it by one).
	CaseRowVersion int64 `json:"case_row_version"`
}

// QuarantinedDispute is one quarantined case as the supervisor's work list shows it.
type QuarantinedDispute struct {
	DisputeID            string        `json:"dispute_id"`
	ObligationID         string        `json:"obligation_id"`
	LegalEntityID        string        `json:"legal_entity_id"`
	Status               DisputeStatus `json:"status"`
	OutcomeCode          *OutcomeCode  `json:"outcome_code,omitempty"`
	RaisedBy             string        `json:"raised_by"`
	RowVersion           int64         `json:"row_version"`
	ReconciliationStatus string        `json:"reconciliation_status"`
	QuarantineReason     string        `json:"quarantine_reason"`
	QuarantinedAt        time.Time     `json:"quarantined_at"`
	// Reconciliations is every proposal made for the case, oldest first.
	Reconciliations []QuarantineReconciliation `json:"reconciliations"`
}

// ProposeQuarantineReconciliationRequest is the reviewer's chosen mapping. The case's row_version travels as
// expected_version (mandatory).
type ProposeQuarantineReconciliationRequest struct {
	ProposedBy string `json:"proposed_by,omitempty"`
	// TargetState is RESOLVED (with one of the four merits outcomes) or WITHDRAWN (with outcome WITHDRAWN).
	TargetState       DisputeStatus `json:"target_state"`
	OutcomeCode       OutcomeCode   `json:"outcome_code"`
	Reason            string        `json:"reason"`
	ScopeItems        []ScopeItem   `json:"scope_items,omitempty"`
	EvidenceRefs      []string      `json:"evidence_refs"`
	PolicyVersion     string        `json:"policy_version"`
	DecisionDate      string        `json:"decision_date"`
	EffectiveDate     string        `json:"effective_date"`
	RemedyCommandRefs []string      `json:"remedy_command_refs,omitempty"`
}

// DecideQuarantineReconciliationRequest approves or rejects a proposal. A rejection must say why.
type DecideQuarantineReconciliationRequest struct {
	DecidedBy string `json:"decided_by,omitempty"`
	Note      string `json:"note,omitempty"`
}

// Validate checks the proposal against the Q8 taxonomy. Outcomes and states are matched exactly: no case folding,
// trimming or free text.
func (r *ProposeQuarantineReconciliationRequest) Validate() error {
	r.Reason, r.PolicyVersion = strings.TrimSpace(r.Reason), strings.TrimSpace(r.PolicyVersion)
	r.DecisionDate, r.EffectiveDate = strings.TrimSpace(r.DecisionDate), strings.TrimSpace(r.EffectiveDate)
	r.EvidenceRefs, r.RemedyCommandRefs, r.ScopeItems = cleanRefs(r.EvidenceRefs), cleanRefs(r.RemedyCommandRefs), cleanItems(r.ScopeItems)
	if r.Reason == "" {
		return InvalidFact("reason is required")
	}
	switch r.TargetState {
	case DisputeResolved:
		if err := validateDecision(r.OutcomeCode, r.PolicyVersion, r.DecisionDate, r.EffectiveDate, "", r.ScopeItems, r.RemedyCommandRefs); err != nil {
			return err
		}
	case DisputeWithdrawn:
		if r.OutcomeCode != OutcomeWithdrawn {
			return InvalidFact("a WITHDRAWN target state carries exactly the outcome WITHDRAWN")
		}
		if r.PolicyVersion == "" {
			return InvalidFact("policy_version (the rule version the reconciliation was taken under) is required")
		}
		dd, err := time.Parse(DateLayout, r.DecisionDate)
		if err != nil {
			return InvalidFact("decision_date is required as YYYY-MM-DD")
		}
		if _, err := time.Parse(DateLayout, r.EffectiveDate); err != nil {
			return InvalidFact("effective_date is required as YYYY-MM-DD")
		}
		if dd.After(time.Now().UTC().Truncate(24 * time.Hour)) {
			return InvalidFact("decision_date may not be in the future")
		}
		if len(r.ScopeItems) > 0 || len(r.RemedyCommandRefs) > 0 {
			return InvalidFact("a withdrawal decides nothing on the merits: scope_items and remedy_command_refs do not apply")
		}
	default:
		return InvalidFact("target_state must be exactly RESOLVED or WITHDRAWN")
	}
	if len(r.EvidenceRefs) == 0 {
		return ErrEvidenceRequired
	}
	return nil
}

// Validate checks an approval (note optional) or, with reject, a rejection (note required).
func (r *DecideQuarantineReconciliationRequest) Validate(reject bool) error {
	r.Note = strings.TrimSpace(r.Note)
	if reject && r.Note == "" {
		return InvalidFact("note (the reason for rejecting the proposal) is required")
	}
	return nil
}

// ErrExpectedVersionRequired means a quarantine reconciliation command carried no expected_version. Unlike the older
// dispute commands, where it is optional, it is mandatory here: the reviewer states the case row_version they reconcile.
var ErrExpectedVersionRequired = errors.New("expected_version (the case row_version) is required")
