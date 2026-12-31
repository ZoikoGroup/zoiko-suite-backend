package domain

import "testing"

func TestMatter_AccessList(t *testing.T) {
	m := Matter{OpenedBy: "opener", PrivilegeClass: PrivilegePrivileged}
	counsel := []Counsel{
		{PrincipalID: "inside", AccessFrom: "2026-01-01", AccessUntil: "2026-06-30"},
		{PrincipalID: "open-ended", AccessFrom: "2026-01-01"},
		{PrincipalID: "", AccessFrom: "2026-01-01"},
	}
	cases := []struct {
		who, date string
		want      bool
	}{
		{"opener", "2030-01-01", true},
		{"inside", "2026-03-01", true},
		{"inside", "2026-06-30", true},
		{"inside", "2026-07-01", false}, // external window has closed
		{"inside", "2025-12-31", false}, // not started
		{"open-ended", "2040-01-01", true},
		{"stranger", "2026-03-01", false},
		{"", "2026-03-01", false}, // anonymous never matches the unnamed counsel
	}
	for _, c := range cases {
		if got := m.CanSee(c.who, counsel, c.date); got != c.want {
			t.Errorf("CanSee(%q,%s) = %v, want %v", c.who, c.date, got, c.want)
		}
	}
	std := Matter{OpenedBy: "opener", PrivilegeClass: PrivilegeStandard}
	if !std.CanSee("stranger", nil, "2026-03-01") {
		t.Error("a STANDARD matter should be visible without being on the list")
	}
}

func TestMatterDeadline_Derive(t *testing.T) {
	cases := []struct {
		status, due, want string
	}{
		{"OPEN", "2026-05-02", "OPEN"},
		{"OPEN", "2026-05-01", "OPEN"}, // due today is not overdue
		{"OPEN", "2026-04-30", "OVERDUE"},
		{"COMPLETED", "2026-01-01", "COMPLETED"},
	}
	for _, c := range cases {
		d := MatterDeadline{Status: c.status, DueDate: c.due}
		d.Derive("2026-05-01")
		if d.EffectiveStatus != c.want {
			t.Errorf("%s due %s: %s, want %s", c.status, c.due, d.EffectiveStatus, c.want)
		}
	}
}

func TestAssignCounselRequest_ExternalIsBounded(t *testing.T) {
	ok := AssignCounselRequest{Kind: "EXTERNAL", DisplayName: "Firm LLP", AccessUntil: "2026-12-31", Scope: "arbitration"}
	if err := ok.Validate("2026-01-01"); err != nil {
		t.Fatalf("valid external counsel refused: %v", err)
	}
	for name, r := range map[string]AssignCounselRequest{
		"no end":    {Kind: "EXTERNAL", DisplayName: "F", Scope: "x"},
		"no scope":  {Kind: "EXTERNAL", DisplayName: "F", AccessUntil: "2026-12-31"},
		"end<start": {Kind: "INTERNAL", DisplayName: "F", AccessFrom: "2026-05-01", AccessUntil: "2026-04-01"},
		"bad kind":  {Kind: "OTHER", DisplayName: "F"},
		"no name":   {Kind: "INTERNAL"},
		"bad date":  {Kind: "INTERNAL", DisplayName: "F", AccessFrom: "yesterday"},
	} {
		if err := r.Validate("2026-01-01"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	in := AssignCounselRequest{Kind: "INTERNAL", DisplayName: "GC"}
	if err := in.Validate("2026-01-01"); err != nil || in.AccessFrom != "2026-01-01" {
		t.Errorf("internal counsel should default access_from to today: %v %q", err, in.AccessFrom)
	}
}

func TestRequestValidation(t *testing.T) {
	if err := (&CompleteDeadlineRequest{}).Validate("2026-01-01"); err == nil {
		t.Error("a deadline completed without evidence was accepted")
	}
	if err := (&OpenMatterRequest{LegalEntityID: "le", MatterType: "LITIGATION", Title: "x", PrivilegeClass: "SECRET"}).Validate(); err == nil {
		t.Error("an unknown privilege class was accepted")
	}
	o := OpenMatterRequest{LegalEntityID: "le", MatterType: "LITIGATION", Title: " x "}
	if err := o.Validate(); err != nil || o.PrivilegeClass != PrivilegeStandard || o.Title != "x" {
		t.Errorf("defaults: %v %+v", err, o)
	}
	amt := 5.0
	if err := (&RecordSettlementRequest{SettlementRef: "s", SettledOn: "2026-01-01", Amount: &amt}).Validate(); err == nil {
		t.Error("an amount without a currency was accepted")
	}
	if err := (&RequestHoldRequest{Reason: "r", ScopeDescription: "s"}).Validate(); err == nil {
		t.Error("a hold request without an authority was accepted")
	}
	if err := (&ReopenMatterRequest{}).Validate(); err == nil {
		t.Error("reopen without a reason was accepted")
	}
}
