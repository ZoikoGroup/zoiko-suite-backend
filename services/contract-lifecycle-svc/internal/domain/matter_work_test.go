package domain

import "testing"

func TestCloseBlockers(t *testing.T) {
	for in, want := range map[string]CloseBlockers{
		"":                             {Deadlines: true, Holds: true},
		"none":                         {Holds: true},
		"workstreams":                  {Holds: true, Workstreams: true},
		"holds":                        {Holds: true},
		"deadlines, holds,workstreams": {Deadlines: true, Holds: true, Workstreams: true},
	} {
		got, err := ParseCloseBlockers(in)
		if err != nil || got != want {
			t.Errorf("ParseCloseBlockers(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	if _, err := ParseCloseBlockers("hold"); err == nil {
		t.Error("a misspelt blocker must be refused, not ignored")
	}
}

func TestWorkstreamSteps(t *testing.T) {
	if !WorkstreamPlanned.CanMoveTo(WorkstreamActive) || WorkstreamPlanned.CanMoveTo(WorkstreamCompleted) {
		t.Error("a planned workstream is started before it is completed")
	}
	for _, s := range []WorkstreamStatus{WorkstreamCompleted, WorkstreamAbandoned} {
		if s.CanMoveTo(WorkstreamActive) {
			t.Errorf("%s is final", s)
		}
	}
}

func TestSpendLinkRequest(t *testing.T) {
	r := AddSpendLinkRequest{Kind: "AP_INVOICE", Reference: " INV-1 ", Amount: "10.5", Currency: "gbp"}
	if err := r.Validate(); err != nil || r.Amount != "10.50" || r.Currency != "GBP" || r.Reference != "INV-1" {
		t.Errorf("%+v %v", r, err)
	}
	bad := AddSpendLinkRequest{Kind: "AP_INVOICE", Reference: "x", Amount: "1.005", Currency: "GBP"}
	if bad.Validate() == nil {
		t.Error("three decimal places accepted")
	}
}
