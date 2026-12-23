package domain

import (
	"strings"
	"testing"
)

// CTO round-2 directive Q8: lifecycle, controlled outcome taxonomy and the mandatory decision facts.

func TestCanTransition_EveryPairOfTheLifecycle(t *testing.T) {
	all := []DisputeStatus{DisputeOpen, DisputeInReview, DisputeEscalated, DisputeResolved, DisputeWithdrawn}
	permitted := map[[2]DisputeStatus]bool{
		{DisputeOpen, DisputeInReview}:       true,
		{DisputeOpen, DisputeWithdrawn}:      true,
		{DisputeInReview, DisputeEscalated}:  true,
		{DisputeInReview, DisputeResolved}:   true,
		{DisputeInReview, DisputeWithdrawn}:  true,
		{DisputeEscalated, DisputeResolved}:  true,
		{DisputeEscalated, DisputeWithdrawn}: true,
	}
	for _, from := range all {
		for _, to := range all {
			want := permitted[[2]DisputeStatus{from, to}]
			if got := CanTransition(from, to); got != want {
				t.Errorf("CanTransition(%s -> %s) = %v, want %v", from, to, got, want)
			}
		}
	}
	// no state is skipped: OPEN cannot go to ESCALATED or RESOLVED directly
	if CanTransition(DisputeOpen, DisputeEscalated) || CanTransition(DisputeOpen, DisputeResolved) {
		t.Fatal("a state was skipped")
	}
}

func TestLegacyStatusName(t *testing.T) {
	for in, want := range map[string]string{"RAISED": "OPEN", "UNDER_REVIEW": "IN_REVIEW", "ESCALATED": "ESCALATED", "RESOLVED": "RESOLVED", "": ""} {
		if got := LegacyStatusName(in); got != want {
			t.Errorf("LegacyStatusName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOutcomeTaxonomy_WithdrawnIsNotAMeritsOutcome(t *testing.T) {
	for _, o := range []OutcomeCode{OutcomeUpheld, OutcomeRejected, OutcomePartiallyUpheld, OutcomeSettled} {
		if !o.Valid() || !o.MeritsOutcome() {
			t.Errorf("%s must be a valid merits outcome", o)
		}
	}
	if !OutcomeWithdrawn.Valid() || OutcomeWithdrawn.MeritsOutcome() {
		t.Error("WITHDRAWN is a valid code but never a merits outcome")
	}
	for _, o := range []OutcomeCode{"", "upheld", " UPHELD", "UPHELD ", "MAYBE", "PARTIAL", "RESOLVED", "Settled"} {
		if o.Valid() {
			t.Errorf("free text %q accepted as an outcome", o)
		}
	}
	if OutcomeRejected.RequiresRemedy() || !OutcomeUpheld.RequiresRemedy() || !OutcomePartiallyUpheld.RequiresRemedy() || !OutcomeSettled.RequiresRemedy() {
		t.Error("remedy requirement per outcome is wrong")
	}
}

func completeResolve(o OutcomeCode) ResolveDisputeRequest {
	r := ResolveDisputeRequest{Resolution: "reason", OutcomeCode: o, PolicyVersion: "dp-1", EvidenceRefs: []string{"v://1"},
		DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"}
	if o == OutcomePartiallyUpheld {
		r.ScopeItems = []ScopeItem{{Issue: "penalty", Reason: "delivered on time"}}
	}
	if o != OutcomeRejected {
		r.RemedyCommandRefs = []string{"cmd://remedy/1"}
	}
	return r
}

func TestResolveValidation_MandatoryDecisionFacts(t *testing.T) {
	for _, o := range []OutcomeCode{OutcomeUpheld, OutcomeRejected, OutcomePartiallyUpheld, OutcomeSettled} {
		r := completeResolve(o)
		if err := r.Validate(); err != nil {
			t.Fatalf("%s: complete decision refused: %v", o, err)
		}
	}
	cases := map[string]func(r *ResolveDisputeRequest){
		"WITHDRAWN as a merits outcome": func(r *ResolveDisputeRequest) { r.OutcomeCode = OutcomeWithdrawn },
		"free-text outcome":             func(r *ResolveDisputeRequest) { r.OutcomeCode = "granted in part" },
		"lower-case outcome":            func(r *ResolveDisputeRequest) { r.OutcomeCode = "upheld" },
		"no outcome":                    func(r *ResolveDisputeRequest) { r.OutcomeCode = "" },
		"no reason":                     func(r *ResolveDisputeRequest) { r.Resolution = " " },
		"no rule version":               func(r *ResolveDisputeRequest) { r.PolicyVersion = "" },
		"no decision date":              func(r *ResolveDisputeRequest) { r.DecisionDate = "" },
		"bad decision date":             func(r *ResolveDisputeRequest) { r.DecisionDate = "01/12/2026" },
		"future decision date":          func(r *ResolveDisputeRequest) { r.DecisionDate = "2999-01-01" },
		"no effective date":             func(r *ResolveDisputeRequest) { r.EffectiveDate = "" },
		"no remedy refs on UPHELD":      func(r *ResolveDisputeRequest) { r.RemedyCommandRefs = nil },
		"bad scope":                     func(r *ResolveDisputeRequest) { r.ResolutionScope = "EVERYTHING" },
	}
	for name, mut := range cases {
		r := completeResolve(OutcomeUpheld)
		mut(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// no evidence is its own error
	r := completeResolve(OutcomeUpheld)
	r.EvidenceRefs = nil
	if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "evidence") {
		t.Errorf("no evidence: %v", err)
	}
	// itemised scope: required for PARTIALLY_UPHELD, refused elsewhere, every item complete
	r = completeResolve(OutcomePartiallyUpheld)
	r.ScopeItems = nil
	if r.Validate() == nil {
		t.Error("PARTIALLY_UPHELD without itemised scope accepted")
	}
	r = completeResolve(OutcomePartiallyUpheld)
	r.ScopeItems = []ScopeItem{{Issue: "penalty", Reason: ""}}
	if r.Validate() == nil {
		t.Error("scope item without a reason accepted")
	}
	r = completeResolve(OutcomeUpheld)
	r.ScopeItems = []ScopeItem{{Issue: "x", Reason: "y"}}
	if r.Validate() == nil {
		t.Error("scope items on UPHELD accepted")
	}
}

func TestSuccessorValidation_NeedsTheSupersededVersionAndAFullDecision(t *testing.T) {
	zero := 0
	ok := SuccessorDecisionRequest{SupersedesVersion: &zero, OutcomeCode: OutcomeSettled, Reason: "settlement signed", EvidenceRefs: []string{"v://s"},
		PolicyVersion: "dp-2", DecisionDate: "2026-12-10", EffectiveDate: "2026-12-20", RemedyCommandRefs: []string{"cmd://settle/1"}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("complete successor refused: %v", err)
	}
	for name, mut := range map[string]func(r *SuccessorDecisionRequest){
		"no supersedes_version": func(r *SuccessorDecisionRequest) { r.SupersedesVersion = nil },
		"negative version":      func(r *SuccessorDecisionRequest) { v := -1; r.SupersedesVersion = &v },
		"WITHDRAWN":             func(r *SuccessorDecisionRequest) { r.OutcomeCode = OutcomeWithdrawn },
		"free text":             func(r *SuccessorDecisionRequest) { r.OutcomeCode = "settled-ish" },
		"no reason":             func(r *SuccessorDecisionRequest) { r.Reason = "" },
		"no evidence":           func(r *SuccessorDecisionRequest) { r.EvidenceRefs = nil },
		"no dates":              func(r *SuccessorDecisionRequest) { r.DecisionDate, r.EffectiveDate = "", "" },
		"no remedy":             func(r *SuccessorDecisionRequest) { r.RemedyCommandRefs = nil },
	} {
		r := ok
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
