package domain

import "testing"

func filing(id, status string, overdue bool) RunFiling {
	return RunFiling{FilingID: id, FilingType: "DEMO_PAYROLL_RETURN", FilingAuthority: "DEMO-AUTHORITY", PeriodKey: "2026-11", DueDate: "2026-12-19", Status: status, Overdue: overdue, RejectionReason: "mismatch"}
}

func TestSummarizeFilings_OnlyAnAcknowledgementCountsAsDone(t *testing.T) {
	cases := []struct {
		name string
		fs   []RunFiling
		want string
	}{
		{"none", nil, FilingsNoneRegistered},
		{"all confirmed", []RunFiling{filing("a", FilingConfirmed, false)}, FilingsComplete},
		{"sent, not acknowledged (AT-18)", []RunFiling{filing("a", FilingConfirmed, false), filing("b", FilingSubmitted, false)}, FilingsAwaitingAuthority},
		{"rejected", []RunFiling{filing("a", FilingRejected, false), filing("b", FilingSubmitted, false)}, FilingsActionRequired},
		{"not sent", []RunFiling{filing("a", FilingScheduled, true)}, FilingsActionRequired},
	}
	for _, c := range cases {
		if got := SummarizeFilings(c.fs); got.State != c.want {
			t.Errorf("%s: state %s, want %s (%+v)", c.name, got.State, c.want, got)
		}
	}
	s := SummarizeFilings([]RunFiling{filing("a", FilingScheduled, true), filing("b", FilingSubmitted, false), filing("c", FilingRejected, false), filing("d", FilingConfirmed, false)})
	if s.Total != 4 || s.Confirmed != 1 || s.AwaitingAuthority != 1 || s.Rejected != 1 || s.NotSubmitted != 1 || s.Overdue != 1 {
		t.Fatalf("counts: %+v", s)
	}
}

func TestFilingGateFindings(t *testing.T) {
	b, w := FilingGateFindings("run-1", nil, true)
	if len(b) != 1 || b[0].Code != GateNoFilingRegistered || len(w) != 0 {
		t.Fatalf("none registered, required: %+v %+v", b, w)
	}
	b, w = FilingGateFindings("run-1", nil, false)
	if len(b) != 0 || len(w) != 1 || w[0].Code != GateNoFilingRegistered {
		t.Fatalf("none registered, not required: %+v %+v", b, w)
	}
	b, _ = FilingGateFindings("run-1", []RunFiling{
		filing("a", FilingConfirmed, false), filing("b", FilingSubmitted, false),
		filing("c", FilingRejected, false), filing("d", FilingDraftReady, true),
	}, true)
	codes := map[string]string{}
	for _, x := range b {
		codes[x.Subject] = x.Code
	}
	if len(b) != 3 || codes["b"] != GateFilingAwaitingAuthority || codes["c"] != GateFilingRejected || codes["d"] != GateFilingNotSubmitted {
		t.Fatalf("blockers: %+v", b)
	}
	if _, ok := codes["a"]; ok {
		t.Fatal("a confirmed filing must not block")
	}
}
