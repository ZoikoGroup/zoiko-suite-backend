package domain

import "testing"

func TestPermit_Derive(t *testing.T) {
	cases := []struct {
		name string
		p    Permit
		want string
		days *int
	}{
		{"active in date", Permit{Status: PermitActive, ExpiresOn: "2026-09-01"}, "ACTIVE", ptr(92)},
		{"expires today is still valid", Permit{Status: PermitActive, ExpiresOn: "2026-06-01"}, "ACTIVE", ptr(0)},
		{"past expiry", Permit{Status: PermitActive, ExpiresOn: "2026-05-31"}, "EXPIRED", ptr(-1)},
		{"renewal lodged", Permit{Status: PermitActive, ExpiresOn: "2026-07-01", RenewalAppliedOn: "2026-05-01"}, "RENEWAL_PENDING", ptr(30)},
		{"lodged renewal does not hide an expiry", Permit{Status: PermitActive, ExpiresOn: "2026-05-01", RenewalAppliedOn: "2026-04-01"}, "EXPIRED", ptr(-31)},
		{"no expiry never derives expired", Permit{Status: PermitActive}, "ACTIVE", nil},
		{"suspended is not expired", Permit{Status: PermitSuspended, ExpiresOn: "2020-01-01"}, "SUSPENDED", nil},
		{"applied", Permit{Status: PermitApplied}, "APPLIED", nil},
	}
	for _, c := range cases {
		c.p.Derive("2026-06-01")
		if c.p.EffectiveStatus != c.want {
			t.Errorf("%s: %s, want %s", c.name, c.p.EffectiveStatus, c.want)
		}
		if (c.days == nil) != (c.p.DaysToExpiry == nil) || (c.days != nil && *c.days != *c.p.DaysToExpiry) {
			t.Errorf("%s: days %v, want %v", c.name, c.p.DaysToExpiry, c.days)
		}
		if c.p.AuthorityVerified {
			t.Errorf("%s: a permit must never claim to be verified with the authority", c.name)
		}
	}
}

func ptr(i int) *int { return &i }

func TestPermitCondition_Derive(t *testing.T) {
	for _, c := range []struct {
		c    PermitCondition
		want string
	}{
		{PermitCondition{Status: "OPEN", DueDate: "2026-06-01"}, "OPEN"},
		{PermitCondition{Status: "OPEN", DueDate: "2026-05-31"}, "OVERDUE"},
		{PermitCondition{Status: "OPEN"}, "OPEN"}, // a standing condition has no date to be late against
		{PermitCondition{Status: "MET", DueDate: "2020-01-01"}, "MET"},
	} {
		c.c.Derive("2026-06-01")
		if c.c.EffectiveStatus != c.want {
			t.Errorf("%+v: %s, want %s", c.c, c.c.EffectiveStatus, c.want)
		}
	}
}

func TestPermitRequests(t *testing.T) {
	ok := CreatePermitRequest{LegalEntityID: "le", PermitType: "OPERATING_PERMIT", Title: " Site permit ", Authority: "City", JurisdictionID: "GB"}
	if err := ok.Validate(); err != nil || ok.Title != "Site permit" {
		t.Fatalf("valid create: %v", err)
	}
	for name, r := range map[string]CreatePermitRequest{
		"no entity":    {PermitType: "OTHER", Title: "t", Authority: "a", JurisdictionID: "GB"},
		"bad type":     {LegalEntityID: "le", PermitType: "MAGIC", Title: "t", Authority: "a", JurisdictionID: "GB"},
		"no authority": {LegalEntityID: "le", PermitType: "OTHER", Title: "t", JurisdictionID: "GB"},
		"no place":     {LegalEntityID: "le", PermitType: "OTHER", Title: "t", Authority: "a"},
		"bad date":     {LegalEntityID: "le", PermitType: "OTHER", Title: "t", Authority: "a", JurisdictionID: "GB", AppliedOn: "soon"},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("create %s accepted", name)
		}
	}
	if err := (&RecordIssueRequest{PermitNo: "P1", IssuedOn: "2026-01-01"}).Validate(); err == nil {
		t.Error("issue without the permit document was accepted")
	}
	is := RecordIssueRequest{PermitNo: "P1", IssuedOn: "2026-01-01", EvidenceRef: "doc", ExpiresOn: "2027-01-01"}
	if err := is.Validate(); err != nil || is.ValidFrom != "2026-01-01" {
		t.Errorf("valid_from should default to issued_on: %v %q", err, is.ValidFrom)
	}
	if err := (&RecordIssueRequest{PermitNo: "P1", IssuedOn: "2026-01-01", EvidenceRef: "d", ValidFrom: "2026-02-01", ExpiresOn: "2026-01-15"}).Validate(); err == nil {
		t.Error("expiry before valid_from accepted")
	}
	if err := (&MeetConditionRequest{}).Validate("2026-01-01"); err == nil {
		t.Error("condition met without evidence")
	}
	if err := (&RenewRequest{NewExpiresOn: "2030-01-01"}).Validate("2026-01-01"); err == nil {
		t.Error("renewal without evidence")
	}
	if err := (&StatusChangeRequest{}).Validate("2026-01-01"); err == nil {
		t.Error("status change without a reason")
	}
	sc := StatusChangeRequest{Reason: "breach notice"}
	if err := sc.Validate("2026-01-01"); err != nil || sc.EffectiveOn != "2026-01-01" {
		t.Errorf("effective_on default: %v %q", err, sc.EffectiveOn)
	}
	if err := (&RenewalApplicationRequest{}).Validate("2026-01-01"); err == nil {
		t.Error("renewal application without a reference")
	}
}

func TestSubmitApplicationAndRecordExpiryValidation(t *testing.T) {
	today := "2026-06-01"
	s := SubmitApplicationRequest{SubmissionRef: " EA/1 "}
	if err := s.Validate(today); err != nil || s.SubmissionRef != "EA/1" || s.SubmittedOn != today {
		t.Fatalf("valid submit: %v %+v", err, s)
	}
	for name, r := range map[string]SubmitApplicationRequest{
		"no authority reference": {SubmittedOn: today},
		"bad date":               {SubmissionRef: "r", SubmittedOn: "June"},
		"in the future":          {SubmissionRef: "r", SubmittedOn: "2026-07-01"},
	} {
		if r.Validate(today) == nil {
			t.Errorf("submit %s must be refused", name)
		}
	}
	e := RecordExpiryRequest{EvidenceRef: "notice-1"}
	if err := e.Validate(today); err != nil || e.ExpiredOn != today || e.Reason == "" {
		t.Fatalf("valid expiry: %v %+v", err, e)
	}
	for name, r := range map[string]RecordExpiryRequest{
		"no evidence":   {ExpiredOn: today},
		"in the future": {EvidenceRef: "n", ExpiredOn: "2026-07-01"},
		"bad date":      {EvidenceRef: "n", ExpiredOn: "June"},
	} {
		if r.Validate(today) == nil {
			t.Errorf("expiry %s must be refused", name)
		}
	}
}

func TestExpiryBasisSaysWhetherExpiryIsTheAuthoritysOrOnlyTheDate(t *testing.T) {
	past := Permit{Status: PermitActive, ExpiresOn: "2026-01-01"}
	past.Derive("2026-06-01")
	if past.EffectiveStatus != "EXPIRED" || past.ExpiryBasis != "DATE_ONLY" {
		t.Fatalf("an active permit past its date: %+v", past)
	}
	recorded := Permit{Status: PermitExpired, ExpiresOn: "2030-01-01"}
	recorded.Derive("2026-06-01")
	if recorded.EffectiveStatus != "EXPIRED" || recorded.ExpiryBasis != "AUTHORITY_EVIDENCE" || recorded.DaysToExpiry != nil {
		t.Fatalf("an authority-recorded expiry: %+v", recorded)
	}
	live := Permit{Status: PermitActive, ExpiresOn: "2030-01-01"}
	live.Derive("2026-06-01")
	if live.ExpiryBasis != "" {
		t.Fatalf("a live permit has no expiry basis: %+v", live)
	}
	if !PermitExpired.Final() || PermitPending.Final() {
		t.Fatal("expired is final, pending is not")
	}
}
