package domain

import (
	"strings"
	"testing"
	"time"
)

// All fixtures here are SYNTHETIC: invented calendar codes, invented holidays,
// invented anchor dates. They test arithmetic, not any real jurisdiction's law.

func synCal() *CalendarVersion {
	return &CalendarVersion{
		CalendarVersionID: "syn-cal-v1-id", CalendarCode: "synthetic-cal-a", Version: 1, Timezone: "America/New_York",
		WeekendDays: []int{0, 6}, ContentDigest: "synthetic-digest-1",
		Holidays: []Holiday{{Date: "2031-01-13", Name: "SYNTHETIC HOLIDAY ONE"}},
	}
}

func mag(n int) *int { return &n }

func synSpec(mod func(*DeadlineSpec)) DeadlineSpec {
	s := DeadlineSpec{AnchorKind: AnchorKindEvent, Direction: DirectionAfter, Magnitude: mag(10), Unit: UnitCalendarDay,
		Inclusion: InclusionExclusive, MonthEndBehaviour: MonthEndClamp, CalendarID: "synthetic-cal-a", CalendarVersion: 1,
		AdjustmentDirection: AdjustmentNone, Timezone: "America/New_York", CutoffTime: "23:59"}
	if mod != nil {
		mod(&s)
	}
	return s
}

var synRef = DeadlineRuleRef{RuleID: "syn-rule-1", Version: 3, Published: true}

func TestEvaluateDeadline_Arithmetic(t *testing.T) {
	cases := []struct {
		name         string
		anchor       string
		mod          func(*DeadlineSpec)
		wantStat     string
		wantAdj      string
		wantAdjusted bool
	}{
		{"after 10 calendar days exclusive", "2031-01-10", nil, "2031-01-20", "2031-01-20", false},
		{"before 10 calendar days exclusive", "2031-01-10", func(s *DeadlineSpec) { s.Direction = DirectionBefore }, "2030-12-31", "2030-12-31", false},
		{"after 10 calendar days inclusive", "2031-01-10", func(s *DeadlineSpec) { s.Inclusion = InclusionInclusive }, "2031-01-19", "2031-01-19", false},
		{"before 10 calendar days inclusive", "2031-01-10", func(s *DeadlineSpec) { s.Direction = DirectionBefore; s.Inclusion = InclusionInclusive }, "2031-01-01", "2031-01-01", false},
		{"zero magnitude after", "2031-01-10", func(s *DeadlineSpec) { s.Magnitude = mag(0) }, "2031-01-10", "2031-01-10", false},
		{"zero magnitude before", "2031-01-10", func(s *DeadlineSpec) { s.Magnitude = mag(0); s.Direction = DirectionBefore }, "2031-01-10", "2031-01-10", false},
		{"zero magnitude months", "2031-01-31", func(s *DeadlineSpec) { s.Magnitude = mag(0); s.Unit = UnitMonth }, "2031-01-31", "2031-01-31", false},
		// month end
		{"31 Jan + 1 month clamp (common year)", "2031-01-31", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitMonth }, "2031-02-28", "2031-02-28", false},
		{"31 Jan + 1 month roll (common year)", "2031-01-31", func(s *DeadlineSpec) {
			s.Magnitude = mag(1)
			s.Unit = UnitMonth
			s.MonthEndBehaviour = MonthEndRollNextMonth
		}, "2031-03-01", "2031-03-01", false},
		{"31 Jan + 1 month clamp (leap year)", "2032-01-31", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitMonth }, "2032-02-29", "2032-02-29", false},
		{"31 Mar - 1 month clamp", "2031-03-31", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitMonth; s.Direction = DirectionBefore }, "2031-02-28", "2031-02-28", false},
		{"31 Mar - 1 month roll", "2031-03-31", func(s *DeadlineSpec) {
			s.Magnitude = mag(1)
			s.Unit = UnitMonth
			s.Direction = DirectionBefore
			s.MonthEndBehaviour = MonthEndRollNextMonth
		}, "2031-03-01", "2031-03-01", false},
		{"31 Jan - 1 month crosses year", "2031-01-31", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitMonth; s.Direction = DirectionBefore }, "2030-12-31", "2030-12-31", false},
		{"month inclusive moves one day toward anchor", "2031-01-15", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitMonth; s.Inclusion = InclusionInclusive }, "2031-02-14", "2031-02-14", false},
		// leap day
		{"29 Feb + 1 year clamp", "2032-02-29", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitYear }, "2033-02-28", "2033-02-28", false},
		{"29 Feb + 1 year roll", "2032-02-29", func(s *DeadlineSpec) {
			s.Magnitude = mag(1)
			s.Unit = UnitYear
			s.MonthEndBehaviour = MonthEndRollNextMonth
		}, "2033-03-01", "2033-03-01", false},
		{"29 Feb + 4 years", "2032-02-29", func(s *DeadlineSpec) { s.Magnitude = mag(4); s.Unit = UnitYear }, "2036-02-29", "2036-02-29", false},
		{"29 Feb - 1 year clamp", "2032-02-29", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitYear; s.Direction = DirectionBefore }, "2031-02-28", "2031-02-28", false},
		{"calendar days across leap day", "2032-02-27", func(s *DeadlineSpec) { s.Magnitude = mag(3) }, "2032-03-01", "2032-03-01", false},
		// business days (2031-01-10 is a Friday; 2031-01-13 is a synthetic holiday)
		{"after 1 business day skips weekend and holiday", "2031-01-10", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitBusinessDay }, "2031-01-14", "2031-01-14", false},
		{"before 1 business day from Tue skips holiday and weekend", "2031-01-14", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.Unit = UnitBusinessDay; s.Direction = DirectionBefore }, "2031-01-10", "2031-01-10", false},
		{"after 3 business days inclusive = 2 steps", "2031-01-14", func(s *DeadlineSpec) {
			s.Magnitude = mag(3)
			s.Unit = UnitBusinessDay
			s.Inclusion = InclusionInclusive
		}, "2031-01-16", "2031-01-16", false},
		{"zero business days", "2031-01-11", func(s *DeadlineSpec) { s.Magnitude = mag(0); s.Unit = UnitBusinessDay }, "2031-01-11", "2031-01-11", false},
		// adjustment
		{"adjust NEXT from Saturday", "2031-01-10", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.AdjustmentDirection = AdjustmentNextBD }, "2031-01-11", "2031-01-14", true},
		{"adjust PREVIOUS from Saturday", "2031-01-10", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.AdjustmentDirection = AdjustmentPrevBD }, "2031-01-11", "2031-01-10", true},
		{"adjust NEXT onto holiday Monday", "2031-01-12", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.AdjustmentDirection = AdjustmentNextBD }, "2031-01-13", "2031-01-14", true},
		{"adjust NEXT, already a business day", "2031-01-14", func(s *DeadlineSpec) { s.Magnitude = mag(1); s.AdjustmentDirection = AdjustmentNextBD }, "2031-01-15", "2031-01-15", false},
		{"no adjustment leaves a Saturday", "2031-01-10", func(s *DeadlineSpec) { s.Magnitude = mag(1) }, "2031-01-11", "2031-01-11", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := EvaluateDeadline(synRef, synSpec(c.mod), DeadlineInputs{AnchorDate: c.anchor}, synCal())
			if res.Status != DeadlineCalculated {
				t.Fatalf("status %s: %s", res.Status, res.Message)
			}
			if res.StatutoryDate != c.wantStat || res.AdjustedDate != c.wantAdj || res.Adjusted != c.wantAdjusted {
				t.Fatalf("statutory/adjusted/adjusted = %s/%s/%v, want %s/%s/%v", res.StatutoryDate, res.AdjustedDate, res.Adjusted, c.wantStat, c.wantAdj, c.wantAdjusted)
			}
			if res.DeadlineAt == nil || res.Receipt.Hash == "" || res.Receipt.StatutoryDate != c.wantStat || res.Receipt.AdjustedDate != c.wantAdj {
				t.Fatalf("incomplete result/receipt: %+v", res.Receipt)
			}
		})
	}
}

func TestEvaluateDeadline_LocalTimeCutoff(t *testing.T) {
	cases := []struct {
		name, anchor, cutoff, wantUTC, wantRule string
	}{
		// 2031-03-09 is the (synthetic-calendar-independent) US spring-forward day: 02:00-03:00 does not exist.
		{"cutoff inside the spring-forward gap", "2031-03-08", "02:30", "2031-03-09T07:00:00Z", LocalTimeNonexistent},
		// 2031-11-02 fall-back: 01:30 occurs twice; the earlier (EDT, UTC-4) is used.
		{"cutoff inside the fall-back fold", "2031-11-01", "01:30", "2031-11-02T05:30:00Z", LocalTimeAmbiguous},
		{"local midnight cutoff (EDT)", "2031-06-09", "00:00", "2031-06-10T04:00:00Z", LocalTimeExact},
		{"local midnight cutoff (EST)", "2031-01-09", "00:00", "2031-01-10T05:00:00Z", LocalTimeExact},
		{"end of day cutoff (EST)", "2031-01-09", "23:59", "2031-01-11T04:59:00Z", LocalTimeExact},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := synSpec(func(s *DeadlineSpec) { s.Magnitude = mag(1); s.CutoffTime = c.cutoff })
			res := EvaluateDeadline(synRef, spec, DeadlineInputs{AnchorDate: c.anchor}, synCal())
			if res.Status != DeadlineCalculated {
				t.Fatalf("status %s: %s", res.Status, res.Message)
			}
			want, _ := time.Parse(time.RFC3339, c.wantUTC)
			if !res.DeadlineAt.Equal(want) || res.LocalTimeRule != c.wantRule {
				t.Fatalf("deadline %s rule %s, want %s rule %s", res.DeadlineAt.Format(time.RFC3339), res.LocalTimeRule, c.wantUTC, c.wantRule)
			}
		})
	}
}

func TestEvaluateDeadline_NotConfigured(t *testing.T) {
	good := synSpec(nil)
	anchor := DeadlineInputs{AnchorDate: "2031-01-10"}
	otherTZ := synCal()
	otherTZ.Timezone = "Europe/London"
	cutoffCal := synCal()
	cc := "17:00"
	cutoffCal.CutoffTime = &cc
	wrongVer := synCal()
	wrongVer.Version = 2
	noBiz := synCal()
	noBiz.WeekendDays = []int{0, 1, 2, 3, 4, 5, 6}
	cases := []struct {
		name string
		ref  DeadlineRuleRef
		spec DeadlineSpec
		cal  *CalendarVersion
		want string
	}{
		{"missing calendar", synRef, good, nil, "not available"},
		{"calendar version differs from the pinned one", synRef, good, wrongVer, "not the pinned"},
		{"calendar zone differs from rule zone", synRef, good, otherTZ, "ambiguous time zone"},
		{"calendar cutoff differs from rule cutoff", synRef, good, cutoffCal, "ambiguous cutoff"},
		{"abbreviation zone", synRef, synSpec(func(s *DeadlineSpec) { s.Timezone = "EST" }), synCal(), "unambiguous IANA"},
		{"Local zone", synRef, synSpec(func(s *DeadlineSpec) { s.Timezone = "Local" }), synCal(), "unambiguous IANA"},
		{"empty zone", synRef, synSpec(func(s *DeadlineSpec) { s.Timezone = "" }), synCal(), "unambiguous IANA"},
		{"fixed offset zone", synRef, synSpec(func(s *DeadlineSpec) { s.Timezone = "+05:30" }), synCal(), "unambiguous IANA"},
		{"unknown region zone", synRef, synSpec(func(s *DeadlineSpec) { s.Timezone = "Mars/Olympus" }), synCal(), "unambiguous IANA"},
		{"unpublished rule", DeadlineRuleRef{RuleID: "x", Version: 1}, good, synCal(), "not published"},
		{"calendar without business days", synRef, synSpec(func(s *DeadlineSpec) { s.Unit = UnitBusinessDay }), noBiz, "no business days"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := EvaluateDeadline(c.ref, c.spec, anchor, c.cal)
			if res.Status != DeadlineNotConfigured || !strings.Contains(res.Message, c.want) {
				t.Fatalf("status %s message %q, want NOT_CONFIGURED containing %q", res.Status, res.Message, c.want)
			}
			if res.StatutoryDate != "" || res.AdjustedDate != "" || res.DeadlineAt != nil || res.Receipt.StatutoryDate != "" || res.Receipt.DeadlineAt != "" {
				t.Fatalf("a NOT_CONFIGURED result must carry no date: %+v", res)
			}
			if res.Receipt.Hash == "" {
				t.Fatal("even a refusal carries a receipt")
			}
		})
	}
}

func TestEvaluateDeadline_NotChecked(t *testing.T) {
	for _, a := range []string{"", "2031-13-40", "10/01/2031"} {
		res := EvaluateDeadline(synRef, synSpec(nil), DeadlineInputs{AnchorDate: a}, synCal())
		if res.Status != DeadlineNotChecked || res.StatutoryDate != "" || res.DeadlineAt != nil {
			t.Fatalf("anchor %q: %+v", a, res)
		}
	}
}

func TestValidateDeadlineSpec(t *testing.T) {
	if err := ValidateDeadlineSpec(synSpec(nil)); err != nil {
		t.Fatalf("a complete spec is valid: %v", err)
	}
	if err := ValidateDeadlineSpec(synSpec(func(s *DeadlineSpec) { s.AnchorKind = AnchorKindOther; s.AnchorLabel = "SYNTHETIC-APPROVED-DATE" })); err != nil {
		t.Fatalf("approved other anchor: %v", err)
	}
	bad := []struct {
		name string
		mod  func(*DeadlineSpec)
		want string
	}{
		{"negative magnitude", func(s *DeadlineSpec) { s.Magnitude = mag(-1) }, "must not be negative"},
		{"negative magnitude, BEFORE", func(s *DeadlineSpec) { s.Magnitude = mag(-30); s.Direction = DirectionBefore }, "must not be negative"},
		{"missing magnitude (no default offset)", func(s *DeadlineSpec) { s.Magnitude = nil }, "magnitude is required"},
		{"missing anchor kind", func(s *DeadlineSpec) { s.AnchorKind = "" }, "anchor_kind is required"},
		{"unknown anchor kind", func(s *DeadlineSpec) { s.AnchorKind = "PERIOD_END" }, "anchor_kind must be"},
		{"other anchor without label", func(s *DeadlineSpec) { s.AnchorKind = AnchorKindOther }, "anchor_label is required"},
		{"label on a non-other anchor", func(s *DeadlineSpec) { s.AnchorLabel = "x" }, "anchor_label is only"},
		{"missing direction", func(s *DeadlineSpec) { s.Direction = "" }, "direction is required"},
		{"lower-case direction", func(s *DeadlineSpec) { s.Direction = "before" }, "direction must be"},
		{"missing unit", func(s *DeadlineSpec) { s.Unit = "" }, "unit is required"},
		{"unknown unit", func(s *DeadlineSpec) { s.Unit = "WEEK" }, "unit must be"},
		{"missing inclusion", func(s *DeadlineSpec) { s.Inclusion = "" }, "inclusion is required"},
		{"inclusive zero", func(s *DeadlineSpec) { s.Inclusion = InclusionInclusive; s.Magnitude = mag(0) }, "INCLUSIVE rule needs"},
		{"missing month-end behaviour", func(s *DeadlineSpec) { s.MonthEndBehaviour = "" }, "month_end_behaviour is required"},
		{"missing calendar id", func(s *DeadlineSpec) { s.CalendarID = "" }, "calendar_id is required"},
		{"missing calendar version", func(s *DeadlineSpec) { s.CalendarVersion = 0 }, "calendar_version is required"},
		{"missing adjustment direction", func(s *DeadlineSpec) { s.AdjustmentDirection = "" }, "adjustment_direction is required"},
		{"missing time zone", func(s *DeadlineSpec) { s.Timezone = "" }, "unambiguous IANA"},
		{"abbreviated time zone", func(s *DeadlineSpec) { s.Timezone = "CET" }, "unambiguous IANA"},
		{"missing cutoff", func(s *DeadlineSpec) { s.CutoffTime = "" }, "cutoff_time is required"},
		{"malformed cutoff", func(s *DeadlineSpec) { s.CutoffTime = "24:00" }, "cutoff_time is required"},
		{"business-day magnitude too large", func(s *DeadlineSpec) { s.Unit = UnitBusinessDay; s.Magnitude = mag(MaxBusinessDayShift + 1) }, "out of range"},
		{"month magnitude too large", func(s *DeadlineSpec) { s.Unit = UnitMonth; s.Magnitude = mag(maxDeadlineMonths + 1) }, "out of range"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateDeadlineSpec(synSpec(c.mod))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want containing %q", err, c.want)
			}
		})
	}
}

func TestEvaluateDeadline_ReplayDeterminism(t *testing.T) {
	spec := synSpec(func(s *DeadlineSpec) { s.Magnitude = mag(1); s.AdjustmentDirection = AdjustmentNextBD })
	in := DeadlineInputs{AnchorDate: "2031-01-10"}
	first := EvaluateDeadline(synRef, spec, in, synCal())
	for i := 0; i < 50; i++ {
		again := EvaluateDeadline(synRef, spec, in, synCal())
		if again.Receipt.Hash != first.Receipt.Hash || again.AdjustedDate != first.AdjustedDate {
			t.Fatalf("replay %d diverged: %s vs %s", i, again.Receipt.Hash, first.Receipt.Hash)
		}
	}
	if len(first.Receipt.Hash) != 64 {
		t.Fatalf("hash %q is not a SHA-256 hex digest", first.Receipt.Hash)
	}
	// Any change of input, rule version or calendar digest changes the hash.
	if h := EvaluateDeadline(synRef, spec, DeadlineInputs{AnchorDate: "2031-01-09"}, synCal()).Receipt.Hash; h == first.Receipt.Hash {
		t.Fatal("a different anchor must change the hash")
	}
	v := synRef
	v.Version++
	if h := EvaluateDeadline(v, spec, in, synCal()).Receipt.Hash; h == first.Receipt.Hash {
		t.Fatal("a different rule version must change the hash")
	}
	c := synCal()
	c.ContentDigest = "synthetic-digest-2"
	if h := EvaluateDeadline(synRef, spec, in, c).Receipt.Hash; h == first.Receipt.Hash {
		t.Fatal("a different calendar digest must change the hash")
	}
}

// A legacy (schema v1) rule with a negative offset keeps producing exactly the
// date it produces today; the only change is that it is flagged.
func TestLegacyNegativeOffset_UnchangedAndFlagged(t *testing.T) {
	legacy := ObligationRule{ObligationRuleID: "syn-legacy", ObligationCode: "SYNTHETIC_OBLIGATION", RuleVersion: 1, Name: "synthetic legacy",
		PeriodBasis: BasisEventDriven, Anchor: AnchorEventDate, OffsetDays: -5, BusinessDayAdjustment: AdjustNone,
		EffectiveFrom: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	res := CalculateDueDate(legacy, nil, DueFacts{EventDate: "2031-01-20"})
	if res.Outcome != DueCalculated || res.UnadjustedDate != "2031-01-15" || res.DueDate != "2031-01-15" {
		t.Fatalf("legacy negative offset must keep evaluating as today (anchor - 5 days): %+v", res)
	}
	if !res.LegacyNegativeOffset {
		t.Fatal("a legacy negative offset must be flagged")
	}
	// A negative month offset mid-year, also unchanged.
	legacy.OffsetDays, legacy.OffsetMonths = 0, -1
	if r := CalculateDueDate(legacy, nil, DueFacts{EventDate: "2031-06-20"}); r.DueDate != "2031-05-20" || !r.LegacyNegativeOffset {
		t.Fatalf("negative months: %+v", r)
	}
	// A normal legacy rule is not flagged and AFTER-style behaviour is as before.
	legacy.OffsetMonths, legacy.OffsetDays = 0, 5
	r := CalculateDueDate(legacy, nil, DueFacts{EventDate: "2031-01-20"})
	if r.DueDate != "2031-01-25" || r.LegacyNegativeOffset {
		t.Fatalf("positive legacy offset: %+v", r)
	}
	// The v1 validator still refuses to author a negative offset.
	legacy.OffsetDays = -1
	if err := ValidateObligationRule(legacy); err == nil {
		t.Fatal("a negative v1 offset must still be rejected at authoring")
	}
}
