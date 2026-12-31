package domain

import "testing"

func appt(status OfficerStatus, start, end, endedOn, basis string) OfficerAppointment {
	return OfficerAppointment{Status: status, TermStart: start, TermEnd: end, EndedOn: endedOn, EndBasis: basis}
}

func TestOfficerEffectiveStatusIsDerivedFromDates(t *testing.T) {
	cases := []struct {
		name  string
		a     OfficerAppointment
		today string
		want  string
	}{
		{"proposed stays proposed", appt(OfficerProposed, "2026-01-01", "", "", ""), "2026-06-01", "PROPOSED"},
		{"approved stays approved", appt(OfficerApproved, "2026-01-01", "", "", ""), "2026-06-01", "APPROVED"},
		{"appointed before the start date", appt(OfficerAppointed, "2026-07-01", "", "", ""), "2026-06-01", "APPOINTED"},
		{"active from the start date", appt(OfficerAppointed, "2026-06-01", "", "", ""), "2026-06-01", "ACTIVE"},
		{"active on the last day of term", appt(OfficerAppointed, "2026-01-01", "2026-06-01", "", ""), "2026-06-01", "ACTIVE"},
		{"expired the day after term end", appt(OfficerAppointed, "2026-01-01", "2026-06-01", "", ""), "2026-06-02", "EXPIRED"},
		{"resigned in the future is still active", appt(OfficerResigned, "2026-01-01", "", "2026-09-01", EndBasisResignation), "2026-06-01", "ACTIVE"},
		{"resigned once the date passes", appt(OfficerResigned, "2026-01-01", "", "2026-03-01", EndBasisResignation), "2026-06-01", "RESIGNED"},
		{"removed once the date passes", appt(OfficerRemoved, "2026-01-01", "", "2026-03-01", EndBasisRemoval), "2026-06-01", "REMOVED"},
		{"term end before resignation is expiry", appt(OfficerResigned, "2026-01-01", "2026-02-01", "2026-03-01", EndBasisResignation), "2026-06-01", "EXPIRED"},
	}
	for _, tc := range cases {
		a := tc.a
		a.Derive(tc.today)
		if a.EffectiveStatus != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, a.EffectiveStatus, tc.want)
		}
		if a.PersonIdentity != "UNVERIFIED" || a.Eligibility != "NOT_CHECKED" {
			t.Errorf("%s: unverified markers missing", tc.name)
		}
	}
}

func TestOfficerHeldOnKeepsTenureAfterEnd(t *testing.T) {
	a := appt(OfficerResigned, "2026-01-01", "", "2026-03-01", EndBasisResignation)
	for date, want := range map[string]bool{"2025-12-31": false, "2026-01-01": true, "2026-03-01": true, "2026-03-02": false} {
		if got := a.HeldOn(date); got != want {
			t.Errorf("HeldOn(%s) = %v, want %v", date, got, want)
		}
	}
	// An appointment never recorded did not hold office on any date.
	if appt(OfficerApproved, "2026-01-01", "", "", "").HeldOn("2026-02-01") {
		t.Error("an approved-only appointment held office")
	}
}

func TestOfficerOverlaps(t *testing.T) {
	a := appt(OfficerAppointed, "2026-01-01", "2026-06-30", "", "")
	cases := map[string]OfficerAppointment{
		"starts inside":      appt(OfficerAppointed, "2026-03-01", "", "", ""),
		"touches last day":   appt(OfficerAppointed, "2026-06-30", "2026-12-31", "", ""),
		"starts day after":   appt(OfficerAppointed, "2026-07-01", "", "", ""),
		"ended before start": appt(OfficerResigned, "2025-01-01", "", "2025-12-31", EndBasisResignation),
	}
	want := map[string]bool{"starts inside": true, "touches last day": true, "starts day after": false, "ended before start": false}
	for name, b := range cases {
		if got := Overlaps(a, b); got != want[name] || Overlaps(b, a) != want[name] {
			t.Errorf("%s: overlap = %v, want %v", name, got, want[name])
		}
	}
}

func TestOfficerRequestValidation(t *testing.T) {
	ok := ProposeAppointmentRequest{LegalEntityID: "le", PersonID: "p", OfficeCategory: OfficeDirector, OfficeTitle: "Non-executive director", TermStart: "2026-01-01"}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid proposal refused: %v", err)
	}
	bad := []func(r *ProposeAppointmentRequest){
		func(r *ProposeAppointmentRequest) { r.PersonID = "" },
		func(r *ProposeAppointmentRequest) { r.OfficeCategory = "MANAGER" },
		func(r *ProposeAppointmentRequest) { r.OfficeTitle = "  " },
		func(r *ProposeAppointmentRequest) { r.TermStart = "01/01/2026" },
		func(r *ProposeAppointmentRequest) { r.TermEnd = "2025-12-31" },
	}
	for i, mut := range bad {
		r := ok
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("bad proposal %d accepted", i)
		}
	}
	if (&RemoveOfficerRequest{RemovedOn: "2026-01-01", Reason: "x"}).Validate() == nil {
		t.Error("a removal without a resolution was accepted")
	}
	if (&RecordAppointmentRequest{}).Validate() == nil {
		t.Error("an appointment without consent was accepted")
	}
	if (&RecordResignationRequest{ResignedOn: "2026-01-01"}).Validate() == nil {
		t.Error("a resignation without evidence was accepted")
	}
	if (&RecordFilingRequest{FilingType: "OTHER", ReceiptRef: "r", FiledOn: "2026-01-01"}).Validate() == nil {
		t.Error("an unknown filing type was accepted")
	}
}
