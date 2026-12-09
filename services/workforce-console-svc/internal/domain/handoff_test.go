package domain

import (
	"errors"
	"strings"
	"testing"
)

func completedAction(t ActionType) Action {
	emp := "11111111-1111-4111-8111-111111111111"
	return Action{ActionID: "a1", ActionType: t, State: StateCompleted, EmployeeID: &emp, RowVersion: 5}
}

func TestGuardCreate(t *testing.T) {
	ok := CreateHandoffRequest{ActionID: "a1", Destination: DestinationPayroll, Version: 5}
	cases := []struct {
		name    string
		mutate  func(*Action, *CreateHandoffRequest)
		receipt string
		want    error
	}{
		{"completed onboarding", func(*Action, *CreateHandoffRequest) {}, "r1", nil},
		{"completed leave", func(a *Action, _ *CreateHandoffRequest) { a.ActionType = TypeLeave }, "r1", nil},
		{"not completed", func(a *Action, _ *CreateHandoffRequest) { a.State = StateInProgress }, "r1", ErrActionNotCompleted},
		{"cancelled is not completed", func(a *Action, _ *CreateHandoffRequest) { a.State = StateCancelled }, "r1", ErrActionNotCompleted},
		{"hr case not handed off", func(a *Action, _ *CreateHandoffRequest) { a.ActionType = TypeHRCase }, "r1", ErrNotHandoffType},
		{"eligibility not handed off", func(a *Action, _ *CreateHandoffRequest) { a.ActionType = TypeEligibility }, "r1", ErrNotHandoffType},
		{"no employee", func(a *Action, _ *CreateHandoffRequest) { a.EmployeeID = nil }, "r1", ErrNoEmployeeLink},
		{"stale version", func(_ *Action, r *CreateHandoffRequest) { r.Version = 4 }, "r1", ErrVersionConflict},
		{"no completion record", func(*Action, *CreateHandoffRequest) {}, "", ErrNoCompletionRecord},
		{"wrong source event", func(_ *Action, r *CreateHandoffRequest) { r.SourceEventID = "other" }, "r1", ErrSourceEventMismatch},
		{"right source event", func(_ *Action, r *CreateHandoffRequest) { r.SourceEventID = "r1" }, "r1", nil},
	}
	for _, c := range cases {
		a, req := completedAction(TypeOnboarding), ok
		c.mutate(&a, &req)
		if got := GuardCreate(a, req, c.receipt); !errors.Is(got, c.want) && got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestValidateAcknowledge(t *testing.T) {
	bad := []AcknowledgeRequest{
		{ExpectedVersion: 1},                                                           // no outcome
		{ExpectedVersion: 0, Outcome: OutcomeAccepted},                                 // no version
		{ExpectedVersion: 1, Outcome: OutcomeRejected},                                 // rejection needs a code
		{ExpectedVersion: 1, Outcome: OutcomeRejected, ReasonCode: "worker not found"}, // free text is not a code
		{ExpectedVersion: 1, Outcome: OutcomeRejected, ReasonCode: "lower_case"},
		{ExpectedVersion: 1, Outcome: OutcomeAccepted, ReasonCode: "WORKER_NOT_FOUND"}, // acceptance has no reason
		{ExpectedVersion: 1, Outcome: OutcomeAccepted, AckRef: strings.Repeat("x", MaxAckRefLen+1)},
		{ExpectedVersion: 1, Outcome: Outcome("MAYBE")},
	}
	for i, r := range bad {
		if ValidateAcknowledge(r) == nil {
			t.Errorf("bad[%d] should be refused: %+v", i, r)
		}
	}
	good := []AcknowledgeRequest{
		{ExpectedVersion: 1, Outcome: OutcomeAccepted, AckRef: "payroll-worker-context"},
		{ExpectedVersion: 2, Outcome: OutcomeRejected, ReasonCode: "WORKER_CONTEXT_INVALID"},
	}
	for i, r := range good {
		if err := ValidateAcknowledge(r); err != nil {
			t.Errorf("good[%d] refused: %v", i, err)
		}
	}
}

func TestGuardAcknowledge(t *testing.T) {
	h := Handoff{State: HandoffPending, RowVersion: 1, RequestedBy: "hr-user"}
	req := AcknowledgeRequest{ExpectedVersion: 1, Outcome: OutcomeAccepted}
	if err := GuardAcknowledge(h, "svc-payroll", req); err != nil {
		t.Fatalf("consumer should be allowed: %v", err)
	}
	if err := GuardAcknowledge(h, "hr-user", req); !errors.Is(err, ErrSelfAcknowledge) {
		t.Errorf("requester must not acknowledge their own handoff: %v", err)
	}
	if err := GuardAcknowledge(h, "svc-payroll", AcknowledgeRequest{ExpectedVersion: 9, Outcome: OutcomeAccepted}); !errors.Is(err, ErrVersionConflict) {
		t.Errorf("stale version: %v", err)
	}
	for _, s := range []HandoffState{HandoffAcknowledged, HandoffRejected} {
		done := h
		done.State = s
		if err := GuardAcknowledge(done, "svc-payroll", req); !errors.Is(err, ErrHandoffTransition) {
			t.Errorf("%s must not be answered again: %v", s, err)
		}
	}
}

func TestGuardRetryOnlyFromRejected(t *testing.T) {
	for _, s := range []HandoffState{HandoffPending, HandoffAcknowledged} {
		if err := GuardRetry(Handoff{State: s, RowVersion: 2}, RetryRequest{ExpectedVersion: 2}); !errors.Is(err, ErrHandoffTransition) {
			t.Errorf("%s must not be retried: %v", s, err)
		}
	}
	if err := GuardRetry(Handoff{State: HandoffRejected, RowVersion: 2}, RetryRequest{ExpectedVersion: 2}); err != nil {
		t.Errorf("rejected may be retried: %v", err)
	}
	if err := GuardRetry(Handoff{State: HandoffRejected, RowVersion: 2}, RetryRequest{ExpectedVersion: 1}); !errors.Is(err, ErrVersionConflict) {
		t.Errorf("stale retry: %v", err)
	}
}
