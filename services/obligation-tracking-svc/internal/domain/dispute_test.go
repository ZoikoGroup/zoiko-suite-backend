package domain

import (
	"errors"
	"testing"
)

func TestScopeBlocks_OrdinaryClosureOnly(t *testing.T) {
	cases := []struct {
		scope   DisputeScope
		blocked []string
	}{
		{ScopeObligation, []string{CmdComplete, CmdWaive, CmdSupersede, CmdBreach}},
		{ScopeFulfilment, []string{CmdComplete, CmdWaive, CmdSupersede, CmdBreach}},
		{ScopeBreach, []string{CmdWaive, CmdSupersede, CmdBreach}},
		{ScopeDueDate, []string{CmdWaive, CmdSupersede, CmdBreach}},
	}
	for _, c := range cases {
		got := c.scope.BlockedCommands()
		if len(got) != len(c.blocked) {
			t.Fatalf("%s blocks %v, want %v", c.scope, got, c.blocked)
		}
		for i := range got {
			if got[i] != c.blocked[i] {
				t.Fatalf("%s blocks %v, want %v", c.scope, got, c.blocked)
			}
		}
	}
	for _, other := range []string{"RecordEvidence", "MarkDue", "MarkInProgress", "Escalate", "Notice"} {
		if ScopeObligation.Blocks(other) {
			t.Fatalf("%s must never be blocked by a case", other)
		}
	}
}

func TestOverlay_DisputedIsDerived_NeverContradictsTheCase(t *testing.T) {
	o := &Obligation{Status: ObligationStatusBreached}
	o.SettleOverlay()
	if o.EffectiveStatus != "BREACHED" || o.BlockedBy(CmdWaive) != nil {
		t.Fatalf("no case: %s", o.EffectiveStatus)
	}
	o.DisputeOverlay = &DisputeOverlay{CaseID: "dsp-1", DisputedScope: ScopeBreach}
	o.SettleOverlay()
	if o.EffectiveStatus != "DISPUTED" || o.Status != ObligationStatusBreached {
		t.Fatalf("with a case: effective %s status %s", o.EffectiveStatus, o.Status)
	}
	if err := o.BlockedBy(CmdBreach); !errors.Is(err, ErrDisputeOpen) {
		t.Fatalf("blocked = %v, want it to match ErrDisputeOpen", err)
	}
	o.DisputeOverlay = nil
	o.SettleOverlay()
	if o.EffectiveStatus != "BREACHED" {
		t.Fatalf("case closed: %s", o.EffectiveStatus)
	}
}

func TestCaseState_DirectiveNames(t *testing.T) {
	for s, want := range map[DisputeStatus]string{DisputeOpen: "OPEN", DisputeInReview: "IN_REVIEW", DisputeEscalated: "ESCALATED", DisputeResolved: "RESOLVED", DisputeWithdrawn: "WITHDRAWN"} {
		if s.CaseState() != want {
			t.Fatalf("%s -> %s, want %s", s, s.CaseState(), want)
		}
	}
}

func TestResolveAndOverrideValidation(t *testing.T) {
	ok := ResolveDisputeRequest{Resolution: "r", OutcomeCode: OutcomeUpheld, PolicyVersion: "p1", EvidenceRefs: []string{"v"},
		DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15", RemedyCommandRefs: []string{"cmd://remedy/1"}}
	if err := ok.Validate(); err != nil || ok.OutcomeCode != OutcomeUpheld {
		t.Fatalf("valid resolve: %v %s", err, ok.OutcomeCode)
	}
	for _, o := range []OutcomeCode{OutcomeUpheld, OutcomeRejected, OutcomePartiallyUpheld, OutcomeSettled, OutcomeWithdrawn} {
		if !o.Valid() {
			t.Fatalf("%s should be valid", o)
		}
	}
	bad := ok
	bad.OutcomeCode = "MAYBE"
	if bad.Validate() == nil {
		t.Fatal("unknown outcome accepted")
	}
	ov := DeadlineOverrideRequest{RevisedDueDate: "2027-01-31", AuthorityReference: "a", EvidenceRefs: []string{"v"}}
	if err := ov.Validate(); err != nil {
		t.Fatalf("valid override: %v", err)
	}
	ov.EvidenceRefs = nil
	if !errors.Is(ov.Validate(), ErrEvidenceRequired) {
		t.Fatal("override without evidence accepted")
	}
}
