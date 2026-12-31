package domain

import (
	"errors"
	"testing"
)

func evaluated(until, renewal, grace string) LicenceAnswer {
	return LicenceAnswer{Outcome: LicenceOutcomeEvaluated, ValidUntil: until, RenewalWindowOpens: renewal, GraceEndsOn: grace}
}

func TestLicenceOffsets_RenewalWindowIsANegativeOffset(t *testing.T) {
	renewal, grace, err := evaluated("2027-03-31", "2026-12-31", "2027-04-30").Offsets()
	if err != nil || renewal == nil || grace == nil {
		t.Fatalf("offsets: %v %v %v", renewal, grace, err)
	}
	if *renewal != -90 || *grace != 30 {
		t.Fatalf("expected -90 and +30, got %d and %d", *renewal, *grace)
	}
	ms := LicenceMilestones(renewal, grace)
	if len(ms) != 2 || ms[0].OffsetSeconds != -90*86400 || ms[0].Kind != MilestoneWarning || ms[1].OffsetSeconds != 30*86400 {
		t.Fatalf("milestones: %+v", ms)
	}
	for _, m := range ms {
		if why := ValidMilestone(m); why != "" {
			t.Fatalf("a derived milestone must be valid: %s", why)
		}
	}
}

func TestLicenceOffsets_AbsentDatesGiveNoOffset(t *testing.T) {
	renewal, grace, err := evaluated("2027-03-31", "", "").Offsets()
	if err != nil || renewal != nil || grace != nil {
		t.Fatalf("expected no offsets, got %v %v %v", renewal, grace, err)
	}
	if got := LicenceMilestones(nil, nil); len(got) != 0 {
		t.Fatalf("no offsets, no milestones: %+v", got)
	}
}

func TestLicenceOffsets_ContradictoryAnswersAreRefused(t *testing.T) {
	for name, a := range map[string]LicenceAnswer{
		"renewal after expiry": evaluated("2027-03-31", "2027-04-02", ""),
		"grace before expiry":  evaluated("2027-03-31", "", "2027-03-30"),
		"bad valid_until":      evaluated("soon", "", ""),
		"bad renewal date":     evaluated("2027-03-31", "later", ""),
	} {
		if _, _, err := a.Offsets(); !errors.Is(err, ErrLicenceAnswerInconsistent) {
			t.Errorf("%s: expected ErrLicenceAnswerInconsistent, got %v", name, err)
		}
	}
}

func TestLicenceOffsets_NoRuleCarriesNoDates(t *testing.T) {
	r, g, err := LicenceAnswer{Outcome: "NO_RULE"}.Offsets()
	if r != nil || g != nil || err != nil {
		t.Fatalf("NO_RULE has no offsets: %v %v %v", r, g, err)
	}
}

func TestLicenceMilestones_OutOfRangeOffsetIsLeftOutNotClamped(t *testing.T) {
	far := -400
	if got := LicenceMilestones(&far, nil); len(got) != 0 {
		t.Fatalf("a renewal window over a year before expiry cannot be a milestone: %+v", got)
	}
}

func TestCreateLicenceEvaluationRequest_Validate(t *testing.T) {
	ok := CreateLicenceEvaluationRequest{LegalEntityID: "e", Jurisdiction: "GB", LicenceCode: "L", IssueDate: "2026-01-01", AsOf: "2026-06-01"}
	if f, _ := ok.Validate(); f != "" {
		t.Fatalf("valid request refused on %s", f)
	}
	bad := ok
	bad.IssueDate = "01/01/2026"
	if f, _ := bad.Validate(); f != "issue_date" {
		t.Fatalf("got %q", f)
	}
	x := "nope"
	bad = ok
	bad.ExpiryDate = &x
	if f, _ := bad.Validate(); f != "expiry_date" {
		t.Fatalf("got %q", f)
	}
}
