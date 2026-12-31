package domain

import (
	"errors"
	"testing"
)

func TestL11_OrdinaryWorkflowAndWithdrawal(t *testing.T) {
	if CanTransition(DisputeOpen, DisputeEscalated) {
		t.Error("OPEN -> ESCALATED must not be allowed directly")
	}
	if !CanTransition(DisputeOpen, DisputeInReview) || !CanTransition(DisputeInReview, DisputeEscalated) {
		t.Error("ordinary workflow OPEN -> IN_REVIEW -> ESCALATED must be allowed")
	}
	for _, from := range []DisputeStatus{DisputeOpen, DisputeInReview, DisputeEscalated} {
		if !CanTransition(from, DisputeWithdrawn) {
			t.Errorf("withdrawal from %s must be allowed", from)
		}
	}
	for _, from := range []DisputeStatus{DisputeResolved, DisputeWithdrawn} {
		if CanTransition(from, DisputeWithdrawn) {
			t.Errorf("a closed case (%s) cannot be withdrawn", from)
		}
	}
}

func TestL11_WithdrawalNeedsReasonAndReportsHoldNotConnected(t *testing.T) {
	r := WithdrawDisputeRequest{WithdrawalReason: "  "}
	if r.Validate() == nil {
		t.Error("withdrawal without a reason accepted")
	}
	d := Dispute{Status: DisputeWithdrawn}
	d.DeriveRemedyState()
	if d.WithdrawalLegalHoldCheck != "NOT_CONNECTED" {
		t.Errorf("legal hold check = %q, must say NOT_CONNECTED", d.WithdrawalLegalHoldCheck)
	}
	open := Dispute{Status: DisputeOpen}
	open.DeriveRemedyState()
	if open.WithdrawalLegalHoldCheck != "" {
		t.Error("an open case reports no hold check")
	}
}

func TestL12_StableReasonCodesAndRemedyState(t *testing.T) {
	r := completeResolve(OutcomeUpheld)
	r.RemedyCommandRefs = nil
	var cf CodedFact
	if err := r.Validate(); !errors.As(err, &cf) || cf.Code != ReasonRemedyReferenceRequired {
		t.Errorf("remedy missing: %v", err)
	}
	for _, o := range []OutcomeCode{OutcomePartiallyUpheld, OutcomeSettled} {
		r := completeResolve(o)
		r.RemedyCommandRefs = nil
		if err := r.Validate(); !errors.As(err, &cf) || cf.Code != ReasonRemedyReferenceRequired {
			t.Errorf("%s remedy missing: %v", o, err)
		}
	}
	rej := completeResolve(OutcomeRejected)
	rej.Resolution = ""
	if err := rej.Validate(); !errors.As(err, &cf) || cf.Code != ReasonRejectionReasonRequired {
		t.Errorf("rejection without reason: %v", err)
	}
	rej = completeResolve(OutcomeRejected)
	rej.EvidenceRefs = nil
	if err := rej.Validate(); !errors.Is(err, ErrEvidenceRequired) {
		t.Errorf("rejection without evidence: %v", err)
	}

	ord, rejected, none := OutcomeUpheld, OutcomeRejected, Dispute{}
	d := Dispute{OutcomeCode: &ord, RemedyCommandRefs: []string{"cmd://r/1"}}
	d.DeriveRemedyState()
	if d.RemedyState != RemedyOrdered || d.RemedyFulfilment != "NOT_RECORDED" {
		t.Errorf("ordered: %+v", d)
	}
	d = Dispute{OutcomeCode: &rejected}
	d.DeriveRemedyState()
	if d.RemedyState != RemedyNotRequired {
		t.Errorf("rejected: %s", d.RemedyState)
	}
	none.DeriveRemedyState()
	if none.RemedyState != RemedyNone {
		t.Errorf("undecided: %s", none.RemedyState)
	}
}
