package domain

import "testing"

func TestNeedsEligibilityCheck(t *testing.T) {
	emp := "e1"
	empty := ""
	onb := Action{ActionType: TypeOnboarding, EmployeeID: &emp}
	cases := []struct {
		name string
		a    Action
		next State
		want bool
	}{
		{"onboarding submitted for review", onb, StateWaitingReview, true},
		{"onboarding completed", onb, StateCompleted, true},
		{"onboarding started is not held", onb, StateInProgress, false},
		{"onboarding blocked is not held", onb, StateBlocked, false},
		{"onboarding cancelled is not held", onb, StateCancelled, false},
		{"onboarding reopened is not held", onb, StateOpen, false},
		{"no employee link: nothing to check", Action{ActionType: TypeOnboarding}, StateCompleted, false},
		{"empty employee link: nothing to check", Action{ActionType: TypeOnboarding, EmployeeID: &empty}, StateCompleted, false},
		{"leave is not an onboarding action", Action{ActionType: TypeLeave, EmployeeID: &emp}, StateCompleted, false},
		{"hr case is not an onboarding action", Action{ActionType: TypeHRCase, EmployeeID: &emp}, StateWaitingReview, false},
	}
	for _, c := range cases {
		if got := NeedsEligibilityCheck(c.a, c.next); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
