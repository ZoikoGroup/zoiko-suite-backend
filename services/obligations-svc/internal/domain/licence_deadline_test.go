package domain

import (
	"strings"
	"testing"
	"time"
)

var dlNow = time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)

func mag(n int) *int { return &n }

func dlFixture() DeadlineInputs {
	return DeadlineInputs{
		Now:    dlNow,
		Permit: &PermitFacts{PermitID: "p-1", PermitVersion: 4, LegalEntityID: "e-1", Jurisdiction: "GB", Status: "ACTIVE", ExpiryDate: "2027-03-31"},
		Decision: &ApplicabilityFacts{ApplicabilityDecisionID: "d-1", Decision: "APPLICABLE", JurisdictionCode: "GB", EntityRef: "e-1",
			SourceRuleRef: "GB_LICENCE_RENEWAL", EffectiveFrom: dlNow.AddDate(-1, 0, 0)},
		Resolution: &RuleResolution{Status: ResolutionResolved, Jurisdiction: "GB", Regime: "GB-TRADE", RuleID: "rule-9", RuleVersion: "2", RuleHash: "sha256:r9v2",
			PackRef: "gb-trade", PackVersion: "1.4.0", AnchorKind: AnchorPermitExpiry, AnchorPrecision: PrecisionDate, Direction: DirectionBefore,
			Magnitude: mag(90), Unit: UnitDays, Convention: ConventionPrevious, CalendarCode: "gb-eng", CalendarVersion: 3, Timezone: "Europe/London",
			CutoffTime: "17:00", EffectiveDate: "2025-01-01", SourceCitation: "Trade Licensing Act 2020 s.14(2)", Approver: "legal-counsel-7", Inclusion: "EXCLUSIVE", MonthEnd: "CLAMP_TO_LAST_DAY", CalendarDigest: "sha256:cal3"},
		Calendar: &CalendarVersion{CalendarCode: "gb-eng", Version: 3, Status: "PUBLISHED", Timezone: "Europe/London", WeekendDays: []int{0, 6},
			Holidays: []string{"2026-12-31"}, ContentDigest: "sha256:cal3"},
	}
}

func TestDeadline_CertifiedPath(t *testing.T) {
	out := EvaluateLicenceDeadline(dlFixture())
	if out.Result != DeadlineCertified || len(out.Reasons) != 0 || out.Action != nil {
		t.Fatalf("expected CERTIFIED, got %s %+v", out.Result, out.Reasons)
	}
	// 2027-03-31 minus 90 days = 2026-12-31 (a holiday); PREVIOUS moves it to 2026-12-30; 17:00 GMT = 17:00Z
	if out.BaseDate != "2026-12-31" || out.DueInstant == nil || out.DueInstant.Format(time.RFC3339) != "2026-12-30T17:00:00Z" {
		t.Fatalf("base %s due %v", out.BaseDate, out.DueInstant)
	}
	if len(out.Adjustments) != 1 || out.Adjustments[0].From != "2026-12-31" || out.Adjustments[0].To != "2026-12-30" {
		t.Fatalf("adjustments: %+v", out.Adjustments)
	}
	r := out.Receipt
	if r == nil || r.RuleHash != "sha256:r9v2" || r.CalendarVer != 3 || r.Timezone != "Europe/London" || r.AnchorPrec != PrecisionDate ||
		!strings.Contains(r.AnchorSource, "permit p-1 v4") || out.ReceiptHash == "" || out.ResolutionHash == "" || out.ContentHash == "" {
		t.Fatalf("receipt incomplete: %+v", r)
	}
}

func TestDeadline_DSTAndMonthClamp(t *testing.T) {
	in := dlFixture()
	in.Resolution.Magnitude, in.Resolution.Unit, in.Resolution.Convention = mag(1), UnitMonths, ConventionNone
	in.Permit.ExpiryDate = "2027-03-31"
	out := EvaluateLicenceDeadline(in)
	if out.BaseDate != "2027-02-28" {
		t.Fatalf("31 March minus one month must clamp to 28 Feb, got %s", out.BaseDate)
	}
	// 17:00 on a BST day is 16:00Z
	in = dlFixture()
	in.Resolution.Direction, in.Resolution.Magnitude, in.Resolution.Convention = DirectionAfter, mag(30), ConventionNone
	in.Permit.ExpiryDate = "2027-04-10"
	out = EvaluateLicenceDeadline(in)
	if out.DueInstant == nil || out.DueInstant.Format(time.RFC3339) != "2027-05-10T16:00:00Z" {
		t.Fatalf("BST cutoff: %v", out.DueInstant)
	}
}

func TestDeadline_EveryMissingOrAmbiguousInputIsUncertifiedWithNoClock(t *testing.T) {
	cases := map[string]struct {
		mutate func(*DeadlineInputs)
		want   string
	}{
		"no permit facts":        {func(i *DeadlineInputs) { i.Permit = nil }, DeadlineNotConfigured},
		"no expiry":              {func(i *DeadlineInputs) { i.Permit.ExpiryDate = "" }, DeadlineNotConfigured},
		"bad expiry":             {func(i *DeadlineInputs) { i.Permit.ExpiryDate = "31/03/2027" }, DeadlineBlocked},
		"provisional permit":     {func(i *DeadlineInputs) { i.Permit.Status = "PENDING" }, DeadlineNotChecked},
		"date-only expired":      {func(i *DeadlineInputs) { i.Permit.Status, i.Permit.ExpiryBasis = "EXPIRED", "DATE_ONLY" }, DeadlineNotChecked},
		"revoked permit":         {func(i *DeadlineInputs) { i.Permit.Status = "REVOKED" }, DeadlineBlocked},
		"no applicability":       {func(i *DeadlineInputs) { i.Decision = nil }, DeadlineNotConfigured},
		"uncertain applicable":   {func(i *DeadlineInputs) { i.Decision.Decision = "UNCERTAIN" }, DeadlineBlocked},
		"not applicable":         {func(i *DeadlineInputs) { i.Decision.Decision = "NOT_APPLICABLE" }, DeadlineBlocked},
		"decision under review":  {func(i *DeadlineInputs) { i.Decision.ReviewRequired = true }, DeadlineNotChecked},
		"decision not effective": {func(i *DeadlineInputs) { i.Decision.EffectiveFrom = dlNow.AddDate(0, 1, 0) }, DeadlineNotChecked},
		"decision other entity":  {func(i *DeadlineInputs) { i.Decision.EntityRef = "e-2" }, DeadlineBlocked},
		"decision other juris":   {func(i *DeadlineInputs) { i.Decision.JurisdictionCode = "FR" }, DeadlineBlocked},
		"decision no rule ref":   {func(i *DeadlineInputs) { i.Decision.SourceRuleRef = "" }, DeadlineNotConfigured},
		"no resolution":          {func(i *DeadlineInputs) { i.Resolution = nil }, DeadlineNotConfigured},
		"no rule":                {func(i *DeadlineInputs) { i.Resolution = &RuleResolution{Status: ResolutionNoRule} }, DeadlineNotChecked},
		"unsupported":            {func(i *DeadlineInputs) { i.Resolution = &RuleResolution{Status: ResolutionUnsupported} }, DeadlineNotChecked},
		"pack not certified":     {func(i *DeadlineInputs) { i.Resolution = &RuleResolution{Status: ResolutionPackNotCertfied} }, DeadlineNotChecked},
		"rule ambiguous":         {func(i *DeadlineInputs) { i.Resolution = &RuleResolution{Status: ResolutionAmbiguous} }, DeadlineBlocked},
		"rule facts refused":     {func(i *DeadlineInputs) { i.Resolution = &RuleResolution{Status: ResolutionInvalidFacts} }, DeadlineBlocked},
		"rule no calendar":       {func(i *DeadlineInputs) { i.Resolution = &RuleResolution{Status: ResolutionNoCalendar} }, DeadlineNotConfigured},
		"rule id":                {func(i *DeadlineInputs) { i.Resolution.RuleID = "" }, DeadlineNotConfigured},
		"rule version":           {func(i *DeadlineInputs) { i.Resolution.RuleVersion = "" }, DeadlineNotConfigured},
		"rule hash":              {func(i *DeadlineInputs) { i.Resolution.RuleHash = "" }, DeadlineNotConfigured},
		"inclusion":              {func(i *DeadlineInputs) { i.Resolution.Inclusion = "" }, DeadlineNotConfigured},
		"month end":              {func(i *DeadlineInputs) { i.Resolution.MonthEnd = "" }, DeadlineNotConfigured},
		"calendar digest":        {func(i *DeadlineInputs) { i.Resolution.CalendarDigest = "" }, DeadlineNotConfigured},
		"calendar digest drift":  {func(i *DeadlineInputs) { i.Calendar.ContentDigest = "sha256:other" }, DeadlineBlocked},
		"inclusive counting":     {func(i *DeadlineInputs) { i.Resolution.Inclusion = "INCLUSIVE" }, DeadlineNotConfigured},
		"month end roll":         {func(i *DeadlineInputs) { i.Resolution.MonthEnd = "ROLL_TO_FIRST_OF_NEXT_MONTH" }, DeadlineNotConfigured},
		"business day unit":      {func(i *DeadlineInputs) { i.Resolution.Unit = UnitBusinessDays }, DeadlineNotConfigured},
		"legacy schema":          {func(i *DeadlineInputs) { i.Resolution = &RuleResolution{Status: ResolutionUnsupportedSchema} }, DeadlineNotChecked},
		"service says not configured": {func(i *DeadlineInputs) {
			i.Resolution.Status, i.Resolution.MissingFields = ResolutionNotConfigured, []string{"approved_at"}
		}, DeadlineNotConfigured},
		"service says not configured, no names": {func(i *DeadlineInputs) { i.Resolution.Status = ResolutionNotConfigured }, DeadlineNotConfigured},
		"regime":                                {func(i *DeadlineInputs) { i.Resolution.Regime = "" }, DeadlineNotConfigured},
		"anchor kind":                           {func(i *DeadlineInputs) { i.Resolution.AnchorKind = "" }, DeadlineNotConfigured},
		"anchor precision":                      {func(i *DeadlineInputs) { i.Resolution.AnchorPrecision = "" }, DeadlineNotConfigured},
		"anchor wants datetime":                 {func(i *DeadlineInputs) { i.Resolution.AnchorPrecision = PrecisionDateTime }, DeadlineNotConfigured},
		"anchor other kind":                     {func(i *DeadlineInputs) { i.Resolution.AnchorKind = "PERIOD_END" }, DeadlineNotConfigured},
		"direction":                             {func(i *DeadlineInputs) { i.Resolution.Direction = "" }, DeadlineNotConfigured},
		"magnitude":                             {func(i *DeadlineInputs) { i.Resolution.Magnitude = nil }, DeadlineNotConfigured},
		"unit":                                  {func(i *DeadlineInputs) { i.Resolution.Unit = "" }, DeadlineNotConfigured},
		"convention":                            {func(i *DeadlineInputs) { i.Resolution.Convention = "" }, DeadlineNotConfigured},
		"calendar code":                         {func(i *DeadlineInputs) { i.Resolution.CalendarCode = "" }, DeadlineNotConfigured},
		"calendar version":                      {func(i *DeadlineInputs) { i.Resolution.CalendarVersion = 0 }, DeadlineNotConfigured},
		"timezone":                              {func(i *DeadlineInputs) { i.Resolution.Timezone = "" }, DeadlineNotConfigured},
		"cutoff":                                {func(i *DeadlineInputs) { i.Resolution.CutoffTime = "" }, DeadlineNotConfigured},
		"effective date":                        {func(i *DeadlineInputs) { i.Resolution.EffectiveDate = "" }, DeadlineNotConfigured},
		"citation":                              {func(i *DeadlineInputs) { i.Resolution.SourceCitation = "" }, DeadlineNotConfigured},
		"approver":                              {func(i *DeadlineInputs) { i.Resolution.Approver = "" }, DeadlineNotConfigured},
		"rule not yet effective":                {func(i *DeadlineInputs) { i.Resolution.EffectiveDate = "2030-01-01" }, DeadlineNotChecked},
		"rule other juris":                      {func(i *DeadlineInputs) { i.Resolution.Jurisdiction = "FR" }, DeadlineBlocked},
		"bad timezone":                          {func(i *DeadlineInputs) { i.Resolution.Timezone, i.Calendar.Timezone = "Mars/Olympus", "" }, DeadlineBlocked},
		"bad cutoff":                            {func(i *DeadlineInputs) { i.Resolution.CutoffTime = "5pm" }, DeadlineBlocked},
		"bad direction":                         {func(i *DeadlineInputs) { i.Resolution.Direction = "AROUND" }, DeadlineBlocked},
		"negative magnitude":                    {func(i *DeadlineInputs) { i.Resolution.Magnitude = mag(-1) }, DeadlineBlocked},
		"no calendar read":                      {func(i *DeadlineInputs) { i.Calendar = nil }, DeadlineNotConfigured},
		"calendar draft":                        {func(i *DeadlineInputs) { i.Calendar.Status = "DRAFT" }, DeadlineNotChecked},
		"calendar other version":                {func(i *DeadlineInputs) { i.Calendar.Version = 2 }, DeadlineBlocked},
		"calendar other tz":                     {func(i *DeadlineInputs) { i.Calendar.Timezone = "Europe/Paris" }, DeadlineBlocked},
		"calendar no weekend":                   {func(i *DeadlineInputs) { i.Calendar.WeekendDays = nil }, DeadlineNotConfigured},
		"upstream due differs": {func(i *DeadlineInputs) {
			i.Resolution.Direction, i.Resolution.Convention, i.Resolution.UpstreamDueDate = DirectionAfter, ConventionNone, "2027-01-01"
		}, DeadlineBlocked},
		"pre gap": {func(i *DeadlineInputs) {
			i.Pre = []Gap{{Result: DeadlineNotConfigured, Code: GapResolverNotConfigured, Detail: "x"}}
		}, DeadlineNotConfigured},
	}
	for name, c := range cases {
		in := dlFixture()
		c.mutate(&in)
		out := EvaluateLicenceDeadline(in)
		if out.Result != c.want {
			t.Errorf("%s: expected %s, got %s %+v", name, c.want, out.Result, out.Reasons)
			continue
		}
		if out.DueInstant != nil || out.Receipt != nil || out.BaseDate != "" || out.ReceiptHash != "" || len(out.Adjustments) != 0 {
			t.Errorf("%s: an uncertified result must hold no clock: %+v", name, out)
		}
		if out.Action == nil || out.Action.ActionType == "" || out.Action.Assignee == "" || len(out.Reasons) == 0 || len(out.Action.Codes) == 0 {
			t.Errorf("%s: an assigned action and reasons are required: %+v", name, out)
		}
	}
}

func TestDeadline_ReplayIsDeterministicAndRuleHashIsStable(t *testing.T) {
	a, b := EvaluateLicenceDeadline(dlFixture()), EvaluateLicenceDeadline(dlFixture())
	if a.ContentHash != b.ContentHash || a.ReceiptHash != b.ReceiptHash || a.ResolutionHash != b.ResolutionHash || !a.DueInstant.Equal(*b.DueInstant) {
		t.Fatalf("replay differs: %+v vs %+v", a, b)
	}
	// the evaluation instant is not part of the conclusion
	later := dlFixture()
	later.Now = dlNow.Add(48 * time.Hour)
	if c := EvaluateLicenceDeadline(later); c.ContentHash != a.ContentHash || c.ReceiptHash != a.ReceiptHash {
		t.Fatal("moving the evaluation instant must not change the conclusion")
	}
	if a.Receipt.RuleHash != "sha256:r9v2" {
		t.Fatalf("the rule hash is the pack's digest, untouched: %s", a.Receipt.RuleHash)
	}
	// a different rule version changes the hash of the resolution and the conclusion, not the engine's arithmetic
	v3 := dlFixture()
	v3.Resolution.RuleVersion, v3.Resolution.RuleHash, v3.Resolution.Magnitude = "3", "sha256:r9v3", mag(60)
	c := EvaluateLicenceDeadline(v3)
	if c.ResolutionHash == a.ResolutionHash || c.ContentHash == a.ContentHash || c.DueInstant.Equal(*a.DueInstant) {
		t.Fatal("a rule version change must change the conclusion")
	}
}

func TestDeadline_ChangeReasonsAreDerivedNotClaimed(t *testing.T) {
	base := dlFixture()
	first := EvaluateLicenceDeadline(base)
	prev := &LicenceDeadlineEvaluation{PermitVersion: &base.Permit.PermitVersion, PermitStatus: &base.Permit.Status, PermitExpiryDate: &base.Permit.ExpiryDate,
		ApplicabilityDecisionID: &base.Decision.ApplicabilityDecisionID, Resolution: first.Resolution, Result: first.Result}

	if got := DeadlineChangeReasons(nil, base, first); len(got) != 1 || got[0] != ChangeInitial {
		t.Fatalf("initial: %v", got)
	}
	corrected := dlFixture()
	corrected.Permit.PermitVersion, corrected.Permit.ExpiryDate = 5, "2027-06-30"
	got := DeadlineChangeReasons(prev, corrected, EvaluateLicenceDeadline(corrected))
	if !has(got, ChangePermitExpiry) || !has(got, ChangePermitVersion) || has(got, ChangeRuleVersion) {
		t.Fatalf("expiry correction: %v", got)
	}
	newRule := dlFixture()
	newRule.Resolution.RuleVersion, newRule.Resolution.RuleHash = "3", "sha256:r9v3"
	got = DeadlineChangeReasons(prev, newRule, EvaluateLicenceDeadline(newRule))
	if !has(got, ChangeRuleVersion) || has(got, ChangePermitExpiry) {
		t.Fatalf("rule change: %v", got)
	}
	status := dlFixture()
	status.Permit.Status = "SUSPENDED"
	if got = DeadlineChangeReasons(prev, status, EvaluateLicenceDeadline(status)); !has(got, ChangePermitStatus) || !has(got, ChangeResultChanged) {
		t.Fatalf("status correction: %v", got)
	}
}

func has(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestJurisdictionCodeSyntax(t *testing.T) {
	for _, ok := range []string{"GB", "US", "US-CA", "GB-ENG", "DE-BY"} {
		if !JurisdictionCodeSyntaxValid(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "gb", "GBR", "G", "US-", "US-california", "US CA", "../etc", "GB;DROP", "UK-LONDON"} {
		if JurisdictionCodeSyntaxValid(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

// A rule the rule service states no released pack for is never certified (CTO round 2, Q2): the pack and its immutable version
// are required, and nothing is defaulted or invented to fill them. The refusal names exactly what is missing and carries no clock.
func TestDeadline_AMissingPackOrVersionIsNeverCertified(t *testing.T) {
	for name, c := range map[string]struct {
		pack, version string
		missing       []string
	}{
		"no pack":         {"", "", []string{"pack_ref", "pack_version"}},
		"no version":      {"gb-trade", "", []string{"pack_version"}},
		"no pack ref":     {"", "1.4.0", []string{"pack_ref"}},
	} {
		in := dlFixture()
		in.Resolution.PackRef, in.Resolution.PackVersion = c.pack, c.version
		out := EvaluateLicenceDeadline(in)
		if out.Result != DeadlineNotConfigured || out.Receipt != nil || out.DueInstant != nil {
			t.Fatalf("%s: %s %+v", name, out.Result, out.Reasons)
		}
		got := map[string]bool{}
		for _, g := range out.Reasons {
			if g.Code == GapRuleFieldMissing {
				got[g.Field] = true
			}
		}
		for _, f := range c.missing {
			if !got[f] {
				t.Errorf("%s: the refusal does not name %s: %+v", name, f, out.Reasons)
			}
		}
	}
	// With the pack and its version stated, the same facts certify and the receipt names the pack.
	out := EvaluateLicenceDeadline(dlFixture())
	if out.Result != DeadlineCertified || out.Receipt == nil || out.Receipt.PackRef == "" || out.Receipt.PackVersion == "" {
		t.Fatalf("%s %+v", out.Result, out.Reasons)
	}
}

func TestDeadline_NotConfiguredNamesEachMissingMemberOnce(t *testing.T) {
	in := dlFixture()
	in.Resolution.Status, in.Resolution.MissingFields = ResolutionNotConfigured, []string{"anchor_precision", "approved_at", "approved_at"}
	in.Resolution.AnchorPrecision = ""
	out := EvaluateLicenceDeadline(in)
	fields := map[string]int{}
	for _, g := range out.Reasons {
		fields[g.Field]++
	}
	if out.Result != DeadlineNotConfigured || fields["anchor_precision"] != 1 || fields["approved_at"] != 1 {
		t.Fatalf("%s %+v", out.Result, out.Reasons)
	}
}
