package domain

import "time"

// Statutory filings for a payroll run (spec ZS-PP-PAY-021-R F09, AT-18, AT-19).
//
// filing-tracker-svc owns the filing requirement and the authority's answer; a
// requirement names the run it reports on (source_type PAYROLL_RUN, source_ref
// = run id). Which returns a jurisdiction requires is configuration in that
// service (FILING_TYPES), never decided here (open decision D07). This file only
// reads what was recorded and says what it means for closing the period.

// SourceTypePayrollRun is filing-tracker's source type for a payroll run.
const SourceTypePayrollRun = "PAYROLL_RUN"

// Filing statuses as filing-tracker-svc records them.
const (
	FilingScheduled  = "SCHEDULED"
	FilingDraftReady = "DRAFT_READY"
	FilingSubmitted  = "SUBMITTED"
	FilingConfirmed  = "CONFIRMED"
	FilingOverdue    = "OVERDUE"
	FilingRejected   = "REJECTED"
)

// RunFiling is one filing requirement as filing-tracker-svc returns it.
type RunFiling struct {
	FilingID                string     `json:"filing_id"`
	LegalEntityID           string     `json:"legal_entity_id"`
	JurisdictionID          string     `json:"jurisdiction_id"`
	FilingAuthority         string     `json:"filing_authority"`
	FilingType              string     `json:"filing_type"`
	PeriodKey               string     `json:"period_key"`
	DueDate                 string     `json:"due_date"`
	Status                  string     `json:"status"`
	Overdue                 bool       `json:"overdue"`
	SubmissionReference     *string    `json:"submission_reference,omitempty"`
	SubmittedAt             *time.Time `json:"submitted_at,omitempty"`
	SubmittedBy             *string    `json:"submitted_by,omitempty"`
	SubmissionEvidenceRef   *string    `json:"submission_evidence_ref,omitempty"`
	ConfirmationReference   *string    `json:"confirmation_reference,omitempty"`
	ConfirmedAt             *time.Time `json:"confirmed_at,omitempty"`
	ConfirmedBy             *string    `json:"confirmed_by,omitempty"`
	ConfirmationEvidenceRef *string    `json:"confirmation_evidence_ref,omitempty"`
	RejectionReason         string     `json:"rejection_reason,omitempty"`
	RejectedAt              *time.Time `json:"rejected_at,omitempty"`
	RejectedBy              *string    `json:"rejected_by,omitempty"`
	RejectionEvidenceRef    *string    `json:"rejection_evidence_ref,omitempty"`
	SourceType              *string    `json:"source_type,omitempty"`
	SourceRef               *string    `json:"source_ref,omitempty"`
}

// Close-gate codes for filings.
const (
	GateFilingsUnreadable       = "FILINGS_UNREADABLE"
	GateFilingsNotChecked       = "FILINGS_NOT_CHECKED"
	GateNoFilingRegistered      = "NO_FILING_REGISTERED"
	GateFilingNotSubmitted      = "FILING_NOT_SUBMITTED"
	GateFilingAwaitingAuthority = "FILING_AWAITING_AUTHORITY"
	GateFilingRejected          = "FILING_REJECTED"
	GateFilingNotLinkable       = "FILING_NOT_LINKABLE"
)

// Overall filing state of one run.
const (
	FilingsNoneRegistered    = "NONE_REGISTERED"
	FilingsComplete          = "COMPLETE"
	FilingsAwaitingAuthority = "AWAITING_AUTHORITY"
	FilingsActionRequired    = "ACTION_REQUIRED"
)

// FilingSummary counts a run's filings by what the authority has said.
type FilingSummary struct {
	Total             int    `json:"total"`
	Confirmed         int    `json:"confirmed"`
	AwaitingAuthority int    `json:"awaiting_authority"`
	Rejected          int    `json:"rejected"`
	NotSubmitted      int    `json:"not_submitted"`
	Overdue           int    `json:"overdue"`
	State             string `json:"state"`
}

// SummarizeFilings: a filing counts as done only when the authority confirmed
// it. A sent filing without an acknowledgement is awaiting the authority (AT-18),
// never done; a rejection needs correcting and resubmitting.
func SummarizeFilings(fs []RunFiling) FilingSummary {
	s := FilingSummary{Total: len(fs)}
	for _, f := range fs {
		switch f.Status {
		case FilingConfirmed:
			s.Confirmed++
		case FilingSubmitted:
			s.AwaitingAuthority++
		case FilingRejected:
			s.Rejected++
		default:
			s.NotSubmitted++
		}
		if f.Overdue {
			s.Overdue++
		}
	}
	switch {
	case s.Total == 0:
		s.State = FilingsNoneRegistered
	case s.Rejected > 0 || s.NotSubmitted > 0:
		s.State = FilingsActionRequired
	case s.AwaitingAuthority > 0:
		s.State = FilingsAwaitingAuthority
	default:
		s.State = FilingsComplete
	}
	return s
}

// FilingGateFindings turns one run's filings into close-gate findings
// (AT-19: close is refused while filings are incomplete). requireFiling makes a
// run with no registered filing a blocker (the default): with D07 open, nothing
// here can say a run owes no return, so the absence is not a pass. Set false, it
// is a warning.
func FilingGateFindings(payrollRunID string, fs []RunFiling, requireFiling bool) (blockers, warnings []GateBlocker) {
	if len(fs) == 0 {
		b := GateBlocker{Code: GateNoFilingRegistered, Subject: payrollRunID, Detail: "no statutory filing is registered for payroll run " + payrollRunID}
		if requireFiling {
			return []GateBlocker{b}, nil
		}
		return nil, []GateBlocker{b}
	}
	for _, f := range fs {
		label := f.FilingType + " to " + f.FilingAuthority + " (" + f.PeriodKey + ", due " + f.DueDate + ")"
		if f.Overdue {
			label += ", overdue"
		}
		switch f.Status {
		case FilingConfirmed:
			continue
		case FilingSubmitted:
			blockers = append(blockers, GateBlocker{Code: GateFilingAwaitingAuthority, Subject: f.FilingID, Detail: label + ": sent, awaiting the authority's acknowledgement"})
		case FilingRejected:
			blockers = append(blockers, GateBlocker{Code: GateFilingRejected, Subject: f.FilingID, Detail: label + ": rejected by the authority: " + f.RejectionReason})
		default:
			blockers = append(blockers, GateBlocker{Code: GateFilingNotSubmitted, Subject: f.FilingID, Detail: label + ": not submitted"})
		}
	}
	return blockers, nil
}
