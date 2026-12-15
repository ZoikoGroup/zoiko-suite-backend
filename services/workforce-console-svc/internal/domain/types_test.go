package domain

import (
	"errors"
	"testing"
)

func sp(s string) *string { return &s }

func TestNextStatesMatchSpecTable(t *testing.T) {
	want := map[State][]State{
		StateOpen:          {StateInProgress, StateCancelled},
		StateInProgress:    {StateWaitingReview, StateBlocked, StateCancelled},
		StateWaitingReview: {StateInProgress, StateCompleted},
		StateBlocked:       {StateInProgress},
		StateCompleted:     nil,
		StateCancelled:     nil,
	}
	for from, tos := range want {
		got := NextStates(from)
		if len(got) != len(tos) {
			t.Fatalf("%s: got %v want %v", from, got, tos)
		}
		for i := range tos {
			if got[i] != tos[i] {
				t.Fatalf("%s: got %v want %v", from, got, tos)
			}
		}
	}
}

func TestGuard(t *testing.T) {
	base := Action{State: StateOpen, AssignedTo: sp("ann")}
	cases := []struct {
		name  string
		a     Action
		actor string
		req   TransitionRequest
		err   error
	}{
		{"start by assignee", base, "ann", TransitionRequest{NextState: StateInProgress}, nil},
		{"start by someone else", base, "bob", TransitionRequest{NextState: StateInProgress}, ErrNotAssigned},
		{"start unassigned", Action{State: StateOpen}, "ann", TransitionRequest{NextState: StateInProgress}, ErrNotAssigned},
		{"skip a state", base, "ann", TransitionRequest{NextState: StateCompleted, Reason: "x"}, ErrInvalidTransition},
		{"submit without evidence", Action{State: StateInProgress}, "ann", TransitionRequest{NextState: StateWaitingReview}, ErrEvidenceRequired},
		{"submit with new evidence", Action{State: StateInProgress}, "ann", TransitionRequest{NextState: StateWaitingReview, EvidenceRef: "doc:1"}, nil},
		{"submit with prior evidence", Action{State: StateInProgress, EvidenceRefs: []string{"doc:1"}}, "ann", TransitionRequest{NextState: StateWaitingReview}, nil},
		{"block needs reason", Action{State: StateInProgress}, "ann", TransitionRequest{NextState: StateBlocked}, ErrReasonRequired},
		{"block with reason", Action{State: StateInProgress}, "ann", TransitionRequest{NextState: StateBlocked, Reason: "waiting on visa"}, nil},
		{"whitespace reason is empty", Action{State: StateInProgress}, "ann", TransitionRequest{NextState: StateBlocked, Reason: "  "}, ErrReasonRequired},
		{"verifier is the submitter", Action{State: StateWaitingReview, SubmittedBy: sp("ann")}, "ann", TransitionRequest{NextState: StateCompleted, Reason: "ok"}, ErrSeparationOfDuties},
		{"independent verifier", Action{State: StateWaitingReview, SubmittedBy: sp("ann")}, "bob", TransitionRequest{NextState: StateCompleted, Reason: "ok"}, nil},
		{"changes requested needs reason", Action{State: StateWaitingReview}, "bob", TransitionRequest{NextState: StateInProgress}, ErrReasonRequired},
		{"cancel from open", base, "ann", TransitionRequest{NextState: StateCancelled, Reason: "withdrawn"}, nil},
		{"cancel from blocked is not allowed", Action{State: StateBlocked}, "ann", TransitionRequest{NextState: StateCancelled, Reason: "x"}, ErrInvalidTransition},
		{"final states are final", Action{State: StateCompleted}, "ann", TransitionRequest{NextState: StateInProgress, Reason: "x"}, ErrTerminal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Guard(c.a, c.actor, c.req)
			if !errors.Is(err, c.err) {
				t.Fatalf("got %v want %v", err, c.err)
			}
		})
	}
}

func TestGuardKeepsExistingEvidence(t *testing.T) {
	a := Action{State: StateInProgress, EvidenceRefs: []string{"doc:1"}}
	ev, err := Guard(a, "ann", TransitionRequest{NextState: StateWaitingReview, EvidenceRef: "doc:2"})
	if err != nil || len(ev) != 2 || ev[0] != "doc:1" || ev[1] != "doc:2" {
		t.Fatalf("evidence %v err %v", ev, err)
	}
	if len(a.EvidenceRefs) != 1 {
		t.Fatal("Guard must not mutate the stored action")
	}
}

func TestRequiredActionSeparatesVerifyAndCancel(t *testing.T) {
	if RequiredAction(StateWaitingReview, StateCompleted) != ActionVerify {
		t.Fatal("completion needs the verify grant")
	}
	if RequiredAction(StateOpen, StateCancelled) != ActionCancel {
		t.Fatal("cancellation needs the cancel grant")
	}
	if RequiredAction(StateOpen, StateInProgress) != ActionTransition {
		t.Fatal("working an action needs the transition grant")
	}
}

func TestIsConflict(t *testing.T) {
	for _, e := range []error{ErrVersionConflict, ErrInvalidTransition, ErrTerminal} {
		if !IsConflict(e) {
			t.Fatalf("%v should be 409", e)
		}
	}
	if IsConflict(ErrReasonRequired) {
		t.Fatal("missing reason is a 422, not a conflict")
	}
}
