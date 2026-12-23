package domain

import (
	"testing"
	"time"
)

// CTO round 2 directive Q5. Pack ids, jurisdictions, cadences and dates below are SYNTHETIC test data, not legal content.

func packC(key, jur, typ, req, unit string, val int, anchor, from string, ver int) IPReviewPackConstraint {
	return IPReviewPackConstraint{ConstraintID: key + "-v", ConstraintKey: key, ConstraintVersion: ver, Jurisdiction: jur, IPType: typ, Requirement: req,
		MaxUnit: unit, MaxValue: val, RequiredAnchor: anchor, PackID: "TEST-PACK", PackVersion: "0.0.1", Status: PackStatusCertified, EffectiveFrom: from}
}

func asset(created string, filed, registered string) *IPAsset {
	c, _ := time.Parse("2006-01-02", created)
	return &IPAsset{AssetID: "a", IPType: "TRADEMARK", Jurisdiction: "GB", CreatedAt: c, FiledOn: filed, RegisteredOn: registered}
}

func TestResolvePackRequirement_UnknownIsNotNone(t *testing.T) {
	if r := ResolvePackRequirement(nil, "GB", "TRADEMARK", "2026-06-01"); r.Status != PackRequirementUnknown || r.Constraint != nil {
		t.Fatalf("no record must be UNKNOWN, got %+v", r)
	}
	cs := []IPReviewPackConstraint{
		packC("all", "*", "", PackRequireNone, "", 0, "", "2000-01-01", 1),
		packC("gb", "GB", "", PackRequireMaxInterval, CadenceMonths, 6, "", "2020-01-01", 1),
		packC("gb-tm", "GB", "TRADEMARK", PackRequireMaxInterval, CadenceMonths, 3, "", "2020-01-01", 1),
		packC("gb-future", "GB", "TRADEMARK", PackRequireMaxInterval, CadenceMonths, 1, "", "2030-01-01", 1),
	}
	cases := []struct {
		jur, typ, date, want, status string
	}{
		{"GB", "TRADEMARK", "2026-06-01", "gb-tm", PackRequirementConstraint}, // most specific, the future one has not begun
		{"gb", "PATENT", "2026-06-01", "gb", PackRequirementConstraint},      // jurisdiction compared case-insensitively
		{"FR", "PATENT", "2026-06-01", "all", PackRequirementNoneDeclared},   // wildcard declares none
		{"GB", "TRADEMARK", "2031-01-01", "gb-future", PackRequirementConstraint},
	}
	for _, c := range cases {
		r := ResolvePackRequirement(cs, c.jur, c.typ, c.date)
		if r.Status != c.status || r.Constraint == nil || r.Constraint.ConstraintKey != c.want {
			t.Errorf("%+v: got %+v", c, r)
		}
	}
	// a retired or draft record never counts
	cs[1].Status = PackStatusRetired
	cs[2].Status = PackStatusDraft
	if r := ResolvePackRequirement(cs[1:3], "GB", "TRADEMARK", "2026-06-01"); r.Status != PackRequirementUnknown {
		t.Fatalf("non-certified records counted: %+v", r)
	}
}

func TestCreatePackConstraint_RequiresPackIdentityAndCoherentInterval(t *testing.T) {
	good := CreateIPReviewPackConstraintRequest{ConstraintKey: "k1", Jurisdiction: "gb", Requirement: "max_interval", MaxUnit: "months", MaxValue: 6,
		PackID: "P", PackVersion: "1", LegalSourceRef: "ref", EffectiveFrom: "2026-01-01"}
	c, err := good.Build()
	if err != nil || c.Jurisdiction != "GB" || c.Requirement != PackRequireMaxInterval || c.MaxUnit != CadenceMonths {
		t.Fatalf("good: %v %+v", err, c)
	}
	bad := map[string]func(r *CreateIPReviewPackConstraintRequest){
		"no pack id":           func(r *CreateIPReviewPackConstraintRequest) { r.PackID = "" },
		"no pack version":      func(r *CreateIPReviewPackConstraintRequest) { r.PackVersion = " " },
		"no source":            func(r *CreateIPReviewPackConstraintRequest) { r.LegalSourceRef = "" },
		"no jurisdiction":      func(r *CreateIPReviewPackConstraintRequest) { r.Jurisdiction = "" },
		"interval without max": func(r *CreateIPReviewPackConstraintRequest) { r.MaxValue = 0 },
		"months over 120":      func(r *CreateIPReviewPackConstraintRequest) { r.MaxValue = 121 },
		"none with interval":   func(r *CreateIPReviewPackConstraintRequest) { r.Requirement = PackRequireNone },
		"bad anchor":           func(r *CreateIPReviewPackConstraintRequest) { r.RequiredAnchor = "CREATED" },
		"bad date":             func(r *CreateIPReviewPackConstraintRequest) { r.EffectiveFrom = "01/01/2026" },
		"bad ip type":          func(r *CreateIPReviewPackConstraintRequest) { r.IPType = "BOOK" },
	}
	for name, mut := range bad {
		r := good
		mut(&r)
		if _, err := r.Build(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLooserThanFloor_IsConservative(t *testing.T) {
	six := packC("k", "GB", "", PackRequireMaxInterval, CadenceMonths, 6, "", "2020-01-01", 1)
	cases := []struct {
		unit  string
		value int
		want  bool
	}{
		{CadenceMonths, 12, true}, {CadenceMonths, 6, false}, {CadenceMonths, 3, false},
		{CadenceDays, 400, true}, {CadenceDays, 180, false},
		{CadenceMonths, 7, true}, {CadenceDays, 186, false}, // 7 months is at least 196 days; 6 months is at most 186
	}
	for _, c := range cases {
		if got := LooserThanFloor(c.unit, c.value, &six); got != c.want {
			t.Errorf("%s %d: got %v want %v", c.unit, c.value, got, c.want)
		}
	}
	none := packC("n", "*", "", PackRequireNone, "", 0, "", "2020-01-01", 1)
	if LooserThanFloor(CadenceMonths, 120, &none) || LooserThanFloor(CadenceMonths, 120, nil) {
		t.Fatal("no interval means nothing is looser")
	}
}

func TestComputeSchedule_FloorTakesTheEarlierDateAndRecordsIt(t *testing.T) {
	pol := &IPReviewPolicy{PolicyID: "p", PolicyVersion: 1, CadenceUnit: CadenceMonths, CadenceValue: 12, EffectiveFrom: "2020-01-01", LegalAnchor: LegalAnchorNone}
	floor := PackRequirement{Status: PackRequirementConstraint, Constraint: ptrC(packC("gb", "GB", "", PackRequireMaxInterval, CadenceMonths, 6, "", "2020-01-01", 1))}
	c := ComputeSchedule(asset("2026-03-31", "", ""), pol, floor)
	if c.ReviewRequired || c.Next != "2026-09-30" || !c.FloorBinding || c.AnchorKind != AnchorAssetCreated {
		t.Fatalf("floor must win (31 Mar + 6 months clamps to 30 Sep): %+v", c)
	}
	// a policy stricter than the floor is not changed by it
	strict := *pol
	strict.CadenceValue = 3
	if c := ComputeSchedule(asset("2026-03-31", "", ""), &strict, floor); c.Next != "2026-06-30" || c.FloorBinding {
		t.Fatalf("stricter policy: %+v", c)
	}
	// the labelled internal default is under the floor too
	if c := ComputeSchedule(asset("2026-03-31", "", ""), nil, floor); c.Next != "2026-09-30" || !c.FloorBinding || c.Cadence.Basis != CadenceBasisInternalDefault {
		t.Fatalf("default under floor: %+v", c)
	}
	// a day-based floor and a month-based cadence are compared by the dates they give, including leap years
	dayFloor := PackRequirement{Status: PackRequirementConstraint, Constraint: ptrC(packC("d", "GB", "", PackRequireMaxInterval, CadenceDays, 365, "", "2020-01-01", 1))}
	if c := ComputeSchedule(asset("2024-02-29", "", ""), pol, dayFloor); c.Next != "2025-02-28" {
		t.Fatalf("leap anchor: %+v", c) // 29 Feb 2024 + 12 months = 28 Feb 2025; + 365 days = 28 Feb 2025: the same date, not a floor binding
	}
	if c := ComputeSchedule(asset("2023-03-01", "", ""), pol, dayFloor); c.Next != "2024-02-29" || !c.FloorBinding {
		t.Fatalf("365 days from 1 Mar 2023 is 29 Feb 2024 (a leap year), earlier than 1 Mar 2024: %+v", c)
	}
}

func ptrC(c IPReviewPackConstraint) *IPReviewPackConstraint { return &c }

func TestComputeSchedule_AnchorRules(t *testing.T) {
	regPol := &IPReviewPolicy{PolicyID: "p", PolicyVersion: 1, CadenceUnit: CadenceMonths, CadenceValue: 12, EffectiveFrom: "2026-01-01", LegalAnchor: LegalAnchorRegisteredOn}
	unknown := PackRequirement{Status: PackRequirementUnknown}

	// the legal date is used when the asset has it, even one years old: approving a policy is not a reset
	c := ComputeSchedule(asset("2025-06-01", "2018-02-01", "2019-03-15"), regPol, unknown)
	if c.AnchorOn != "2019-03-15" || c.AnchorKind != AnchorLegalRegisteredOn || c.Next != "2020-03-15" || c.ReviewRequired {
		t.Fatalf("legal anchor: %+v", c)
	}
	// no legal date, asset created after the policy took effect: the register creation date
	if c := ComputeSchedule(asset("2026-02-10", "", ""), regPol, unknown); c.AnchorKind != AnchorAssetCreated || c.AnchorOn != "2026-02-10" || c.Next != "2027-02-10" {
		t.Fatalf("creation anchor: %+v", c)
	}
	// no legal date and the asset pre-dates the policy: no date is made up, a review is required
	c = ComputeSchedule(asset("2025-06-01", "", ""), regPol, unknown)
	if !c.ReviewRequired || c.Next != "" || c.AnchorKind != AnchorUnknown || c.Reason != ReasonPreExistingNoLegalDate {
		t.Fatalf("pre-existing: %+v", c)
	}
	// a pack that fixes the anchor is not replaced by the creation date, even for a new asset
	fixed := PackRequirement{Status: PackRequirementConstraint, Constraint: ptrC(packC("f", "GB", "", PackRequireMaxInterval, CadenceMonths, 12, LegalAnchorFiledOn, "2020-01-01", 1))}
	c = ComputeSchedule(asset("2026-02-10", "", "2019-03-15"), regPol, fixed)
	if !c.ReviewRequired || c.Reason != ReasonPackAnchorNotOnRecord || c.Next != "" {
		t.Fatalf("pack-fixed anchor missing: %+v", c)
	}
	if c := ComputeSchedule(asset("2026-02-10", "2019-04-01", ""), regPol, fixed); c.AnchorKind != AnchorLegalFiledOn || c.AnchorOn != "2019-04-01" {
		t.Fatalf("pack anchor overrides the policy's: %+v", c)
	}
	// no policy: the creation date, as before
	if c := ComputeSchedule(asset("2024-01-31", "", ""), nil, unknown); c.AnchorKind != AnchorAssetCreated || c.Next != "2025-01-31" {
		t.Fatalf("default: %+v", c)
	}
}

func TestRetireRequest_BlockedWithoutSuccessorOrException(t *testing.T) {
	cases := []struct {
		name string
		r    RetireIPReviewPolicyRequest
		code string
	}{
		{"no reason", RetireIPReviewPolicyRequest{SuccessorPolicyID: "s", ImpactDigest: "d"}, CodeIPReviewPolicyInvalid},
		{"no successor or exception", RetireIPReviewPolicyRequest{Reason: "r", ImpactDigest: "d"}, CodeRetirementBlocked},
		{"both", RetireIPReviewPolicyRequest{Reason: "r", SuccessorPolicyID: "s", ExceptionRef: "e", ImpactDigest: "d"}, CodeRetirementBlocked},
		{"no digest", RetireIPReviewPolicyRequest{Reason: "r", SuccessorPolicyID: "s"}, CodeRetirementBlocked},
	}
	for _, c := range cases {
		err := c.r.Validate()
		re, ok := err.(*IPReviewError)
		if !ok || re.Code != c.code {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	ok := RetireIPReviewPolicyRequest{Reason: " r ", SuccessorPolicyID: " s ", ImpactDigest: "d"}
	if err := ok.Validate(); err != nil || ok.Reason != "r" || ok.SuccessorPolicyID != "s" {
		t.Fatalf("valid: %v %+v", err, ok)
	}
	exc := RetireIPReviewPolicyRequest{Reason: "r", ExceptionRef: "GOV-1", ImpactDigest: "d"}
	if err := exc.Validate(); err != nil {
		t.Fatalf("exception: %v", err)
	}
}

func TestSuccessorCovers_AndImpactDigestBindsWhatWasShown(t *testing.T) {
	old := &IPReviewPolicy{LegalEntityID: "le-1", IPType: "TRADEMARK", Jurisdiction: "GB"}
	if !SuccessorCovers(&IPReviewPolicy{}, old) || !SuccessorCovers(&IPReviewPolicy{LegalEntityID: "le-1", IPType: "TRADEMARK", Jurisdiction: "gb"}, old) {
		t.Fatal("a wider or equal scope covers")
	}
	for _, narrow := range []*IPReviewPolicy{{LegalEntityID: "le-2"}, {IPType: "PATENT"}, {Jurisdiction: "FR"}, {RiskTier: ""}} {
		if narrow.RiskTier == "" && narrow.LegalEntityID == "" && narrow.IPType == "" && narrow.Jurisdiction == "" {
			continue
		}
		if SuccessorCovers(narrow, old) {
			t.Errorf("%+v must not cover %+v", narrow, old)
		}
	}
	i := &RetirementImpact{PolicyID: "p", PolicyRowVersion: 2, SuccessorPolicyID: "s", GovernedSchedules: 5, OverdueSchedules: 1}
	d := i.ComputeImpactDigest()
	j := *i
	j.GovernedSchedules = 6
	k := *i
	k.SuccessorPolicyID = "t"
	l := *i
	l.PolicyRowVersion = 3
	if d == "" || d == j.ComputeImpactDigest() || d == k.ComputeImpactDigest() || d == l.ComputeImpactDigest() || d != i.ComputeImpactDigest() {
		t.Fatal("digest does not bind the policy version, successor and counts")
	}
}

func TestPolicyBuild_JurisdictionAndLegalAnchor(t *testing.T) {
	r := CreateIPReviewPolicyRequest{PolicyKey: "k1", Jurisdiction: " gb ", LegalAnchor: "registered_on", CadenceUnit: "months", CadenceValue: 6, EffectiveFrom: "2026-01-01", Reason: "r"}
	p, err := r.Build()
	if err != nil || p.Jurisdiction != "GB" || p.LegalAnchor != LegalAnchorRegisteredOn {
		t.Fatalf("build: %v %+v", err, p)
	}
	r2 := CreateIPReviewPolicyRequest{PolicyKey: "k1", CadenceUnit: "MONTHS", CadenceValue: 6, EffectiveFrom: "2026-01-01", Reason: "r"}
	if p, err := r2.Build(); err != nil || p.LegalAnchor != LegalAnchorNone {
		t.Fatalf("default anchor: %v %+v", err, p)
	}
	r3 := r
	r3.LegalAnchor = "CREATED"
	if _, err := r3.Build(); err == nil {
		t.Fatal("unknown legal_anchor accepted")
	}
	// a jurisdiction-scoped policy is only for assets that state that jurisdiction, and outranks an unscoped one
	scoped := IPReviewPolicy{Status: "APPROVED", EffectiveFrom: "2026-01-01", Jurisdiction: "GB", PolicyID: "gb"}
	open := IPReviewPolicy{Status: "APPROVED", EffectiveFrom: "2026-01-01", PolicyID: "open"}
	if got := ResolveIPReviewPolicyFor([]IPReviewPolicy{open, scoped}, "le", "TRADEMARK", "", "GB", "2026-06-01"); got.PolicyID != "gb" {
		t.Fatalf("scoped must win: %+v", got)
	}
	if got := ResolveIPReviewPolicyFor([]IPReviewPolicy{open, scoped}, "le", "TRADEMARK", "", "FR", "2026-06-01"); got.PolicyID != "open" {
		t.Fatalf("other jurisdiction: %+v", got)
	}
	if got := ResolveIPReviewPolicyFor([]IPReviewPolicy{scoped}, "le", "TRADEMARK", "", "", "2026-06-01"); got != nil {
		t.Fatalf("an asset with no jurisdiction is not covered by a scoped policy: %+v", got)
	}
}
