package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func snap2027() *HolidayCalendarSnapshot {
	return &HolidayCalendarSnapshot{
		CalendarCode: "GB-EAW", Version: 3, ContentDigest: "sha256:ref10", EffectiveFrom: "2027-01-01", Timezone: "Europe/London",
		WeekendDays: []int{0, 6},
		Holidays: []SnapshotHoliday{
			{Date: "2027-05-03", Name: "Early May bank holiday"},
			{Date: "2027-12-25", Name: "Christmas Day", ObservedDate: "2027-12-27"},
		},
	}
}

func londonProfile() *RailCalendarProfile {
	return &RailCalendarProfile{
		ProfileID: "p1", BankIdentifier: "BANKGB2L", CurrencyCode: "GBP", RailCode: "FPS_BACS", Availability: RailBusinessDays,
		Timezone: "Europe/London", CutoffTime: "15:30", ValueDateGuaranteed: true, HolidayCalendar: snap2027(),
		ClosureDates: []string{"2027-06-01"}, EffectiveFrom: "2027-01-01", EffectiveTo: "2027-12-31", ContentDigest: "v1:sha256:x",
	}
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func decide(t *testing.T, p *RailCalendarProfile, date, now string) RailDecision {
	t.Helper()
	d, err := EvaluateRailDate(p, date, at(now))
	if err != nil {
		t.Fatalf("%s at %s: %v", date, now, err)
	}
	return d
}

func TestRailDecisionTable(t *testing.T) {
	p := londonProfile()
	for _, c := range []struct {
		name, date, now, reason, nonBusiness string
		due                                  bool
	}{
		{"weekday before cut-off (GMT)", "2027-01-06", "2027-01-06T15:29:59Z", "", "", true},
		{"exactly at cut-off is late", "2027-01-06", "2027-01-06T15:30:00Z", RailReasonCutoffPassed, "", true},
		{"cut-off is rail-local: 15:30 BST is 14:30Z", "2027-07-07", "2027-07-07T14:45:00Z", RailReasonCutoffPassed, "", true},
		{"BST before cut-off", "2027-07-07", "2027-07-07T14:29:00Z", "", "", true},
		{"forward-dated: eligible, not due", "2027-01-08", "2027-01-06T20:00:00Z", "", "", false},
		{"yesterday", "2027-01-05", "2027-01-06T09:00:00Z", RailReasonDateInPast, "", false},
		{"Saturday", "2027-01-09", "2027-01-06T09:00:00Z", RailReasonNonBusinessDay, RailNonBusinessWeekend, false},
		{"Sunday", "2027-01-10", "2027-01-06T09:00:00Z", RailReasonNonBusinessDay, RailNonBusinessWeekend, false},
		{"weekday holiday", "2027-05-03", "2027-05-01T09:00:00Z", RailReasonNonBusinessDay, RailNonBusinessHoliday, false},
		{"holiday on its observed date", "2027-12-27", "2027-12-20T09:00:00Z", RailReasonNonBusinessDay, RailNonBusinessHoliday, false},
		{"the holiday's own date is a weekend", "2027-12-25", "2027-12-20T09:00:00Z", RailReasonNonBusinessDay, RailNonBusinessWeekend, false},
		{"exceptional closure", "2027-06-01", "2027-05-20T09:00:00Z", RailReasonNonBusinessDay, RailNonBusinessClosure, false},
		{"after the certified window (stale)", "2028-01-04", "2027-12-30T09:00:00Z", RailReasonDateNotCovered, "", false},
		{"before the certified window starts", "2026-12-30", "2026-12-28T09:00:00Z", RailReasonDateNotCovered, "", false},
		{"past beats window", "2026-12-31", "2027-01-06T09:00:00Z", RailReasonDateInPast, "", false},
	} {
		d := decide(t, p, c.date, c.now)
		if d.Reason != c.reason || d.Eligible != (c.reason == "") || d.NonBusiness != c.nonBusiness || d.DueToday != c.due {
			t.Errorf("%s: %+v", c.name, d)
		}
		if d.ExecutionDate != c.date || d.ProfileID != "p1" || d.ProfileDigest != "v1:sha256:x" || d.HolidayCalendar == nil ||
			d.HolidayCalendar.Version != 3 || d.HolidayCalendar.ContentDigest != "sha256:ref10" || !d.ValueDateGuaranteed {
			t.Errorf("%s: evidence %+v", c.name, d)
		}
	}
	if d := decide(t, p, "2027-12-27", "2027-12-20T09:00:00Z"); d.HolidayName != "Christmas Day" {
		t.Errorf("holiday name: %+v", d)
	}
	if d := decide(t, p, "2027-01-08", "2027-01-06T20:00:00Z"); d.CutoffAt == nil || !d.CutoffAt.Equal(at("2027-01-08T15:30:00Z")) {
		t.Errorf("a future date reports its cut-off: %+v", d)
	}
	// a rail that cannot guarantee the value date says so on every decision, eligible or not (Q4: "some rails cannot
	// guarantee value date"); what a payment does about it is the caller's decision
	ng := londonProfile()
	ng.ValueDateGuaranteed = false
	for _, date := range []string{"2027-01-08", "2027-01-09"} {
		if d := decide(t, ng, date, "2027-01-06T09:00:00Z"); d.ValueDateGuaranteed {
			t.Errorf("%s: %+v", date, d)
		}
	}
}

// Midnight: "today" is the rail's date, not UTC's.
func TestRailTodayIsRailLocal(t *testing.T) {
	p := londonProfile()
	p.Timezone, p.CutoffTime, p.HolidayCalendar.WeekendDays = "Asia/Tokyo", "15:00", nil
	// 23:30Z on the 4th is 08:30 on the 5th in Tokyo.
	if d := decide(t, p, "2027-01-04", "2027-01-04T23:30:00Z"); d.Reason != RailReasonDateInPast || d.LocalDate != "2027-01-05" {
		t.Errorf("%+v", d)
	}
	if d := decide(t, p, "2027-01-05", "2027-01-04T23:30:00Z"); !d.Eligible || !d.DueToday || !d.CutoffAt.Equal(at("2027-01-05T06:00:00Z")) {
		t.Errorf("%+v", d)
	}
	// and west of UTC: 02:00Z on the 7th is still the 6th in New York
	p.Timezone = "America/New_York"
	if d := decide(t, p, "2027-01-07", "2027-01-07T02:00:00Z"); !d.Eligible || d.DueToday || d.LocalDate != "2027-01-06" {
		t.Errorf("%+v", d)
	}
}

func TestRailCutoffAcrossDST(t *testing.T) {
	london, _ := time.LoadLocation("Europe/London")
	ny, _ := time.LoadLocation("America/New_York")
	d := func(s string) time.Time { x, _ := time.Parse(time.DateOnly, s); return x }
	for _, c := range []struct {
		name, date, hhmm string
		loc              *time.Location
		want             string // "" = does not occur
	}{
		{"spring forward skips 01:30 in London", "2027-03-28", "01:30", london, ""},
		{"fall back repeats 01:30: the earlier one", "2027-10-31", "01:30", london, "2027-10-31T00:30:00Z"},
		{"the day after spring forward", "2027-03-29", "15:30", london, "2027-03-29T14:30:00Z"},
		{"the day before spring forward", "2027-03-27", "15:30", london, "2027-03-27T15:30:00Z"},
		{"spring forward skips 02:30 in New York", "2027-03-14", "02:30", ny, ""},
		{"New York afternoon on the change day", "2027-03-14", "17:00", ny, "2027-03-14T21:00:00Z"},
		{"midnight cut-off", "2027-01-06", "00:00", london, "2027-01-06T00:00:00Z"},
		{"23:59", "2027-01-06", "23:59", ny, "2027-01-07T04:59:00Z"},
	} {
		got, ok := CutoffInstant(d(c.date), c.hhmm, c.loc)
		if c.want == "" {
			if ok {
				t.Errorf("%s: %v", c.name, got)
			}
			continue
		}
		if !ok || !got.Equal(at(c.want)) {
			t.Errorf("%s: %v %v", c.name, got, ok)
		}
	}
	if _, ok := CutoffInstant(d("2027-01-06"), "24:00", london); ok {
		t.Error("24:00 is not a clock time")
	}
	// Through the evaluation: a skipped cut-off refuses the date, never guesses.
	p := londonProfile()
	p.CutoffTime, p.HolidayCalendar.WeekendDays = "01:30", nil
	if dec := decide(t, p, "2027-03-28", "2027-03-20T09:00:00Z"); dec.Reason != RailReasonCutoffUnresolvable {
		t.Errorf("%+v", dec)
	}
	if dec := decide(t, p, "2027-10-31", "2027-10-31T00:45:00Z"); dec.Reason != RailReasonCutoffPassed {
		t.Errorf("the earlier 01:30 has passed: %+v", dec)
	}
}

func TestRailAlwaysIs24x7ButClosuresApply(t *testing.T) {
	p := londonProfile()
	p.Availability, p.CutoffTime, p.HolidayCalendar = RailAlways, "", nil
	if d := decide(t, p, "2027-01-09", "2027-01-09T23:59:00Z"); !d.Eligible || d.CutoffAt != nil || d.HolidayCalendar != nil {
		t.Errorf("Saturday night on a 24/7 rail: %+v", d)
	}
	if d := decide(t, p, "2027-06-01", "2027-06-01T09:00:00Z"); d.Reason != RailReasonNonBusinessDay || d.NonBusiness != RailNonBusinessClosure {
		t.Errorf("%+v", d)
	}
	if d := decide(t, p, "2028-01-01", "2027-12-31T09:00:00Z"); d.Reason != RailReasonDateNotCovered {
		t.Errorf("%+v", d)
	}
}

func TestRailEvaluationInputs(t *testing.T) {
	p := londonProfile()
	for _, bad := range []string{"", "2027-1-6", "2027-02-30", "06/01/2027", "2027-01-06T00:00:00Z"} {
		if _, err := EvaluateRailDate(p, bad, time.Now()); !errors.Is(err, ErrRailDateInvalid) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	p.HolidayCalendar = nil
	if _, err := EvaluateRailDate(p, "2027-01-06", at("2027-01-06T09:00:00Z")); !errors.Is(err, ErrRailProfileInvalid) {
		t.Errorf("a business-day profile without its calendar: %v", err)
	}
	for _, tz := range []string{"", "Local", "Mars/Olympus"} {
		if _, err := LoadRailLocation(tz); !errors.Is(err, ErrRailProfileInvalid) {
			t.Errorf("%q: %v", tz, err)
		}
	}
}

func validParams() ProposeRailCalendarParams {
	return ProposeRailCalendarParams{
		TenantID: "t1", BankIdentifier: " BANKGB2L ", CurrencyCode: "gbp", RailCode: "fps_bacs", Availability: "business_days",
		Timezone: "Europe/London", CutoffTime: "15:30", ValueDateGuaranteed: true, HolidayCalendarCode: "GB-EAW", HolidayCalendarVersion: 3,
		HolidayCalendarDigest: "sha256:ref10", ClosureDates: []string{"2027-06-01", " 2027-06-01", "2027-03-01"},
		EffectiveFrom: "2027-01-01", EffectiveTo: "2027-12-31", EvidenceRef: "bank notice 2026-11", Reason: "launch calendar",
		ProposedBy: "ops-1", RequestKey: "k1",
	}
}

func TestRailProposalValidation(t *testing.T) {
	p := validParams()
	p.Normalize()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.BankIdentifier != "BANKGB2L" || p.CurrencyCode != "GBP" || p.RailCode != "FPS_BACS" || p.Availability != RailBusinessDays ||
		strings.Join(p.ClosureDates, ",") != "2027-03-01,2027-06-01" {
		t.Fatalf("normalized: %+v", p)
	}
	for name, mut := range map[string]func(*ProposeRailCalendarParams){
		"no bank":             func(p *ProposeRailCalendarParams) { p.BankIdentifier = "" },
		"bad currency":        func(p *ProposeRailCalendarParams) { p.CurrencyCode = "GB" },
		"bad rail":            func(p *ProposeRailCalendarParams) { p.RailCode = "fps bacs" },
		"bad availability":    func(p *ProposeRailCalendarParams) { p.Availability = "WEEKDAYS" },
		"bad timezone":        func(p *ProposeRailCalendarParams) { p.Timezone = "GMT+1h" },
		"Local timezone":      func(p *ProposeRailCalendarParams) { p.Timezone = "Local" },
		"no cut-off":          func(p *ProposeRailCalendarParams) { p.CutoffTime = "" },
		"bad cut-off":         func(p *ProposeRailCalendarParams) { p.CutoffTime = "3:30pm" },
		"no holiday calendar": func(p *ProposeRailCalendarParams) { p.HolidayCalendarCode = "" },
		"no version":          func(p *ProposeRailCalendarParams) { p.HolidayCalendarVersion = 0 },
		"no digest":           func(p *ProposeRailCalendarParams) { p.HolidayCalendarDigest = "" },
		"window backwards":    func(p *ProposeRailCalendarParams) { p.EffectiveTo = "2026-12-31"; p.ClosureDates = nil },
		"open window":         func(p *ProposeRailCalendarParams) { p.EffectiveTo = "" },
		"closure outside":     func(p *ProposeRailCalendarParams) { p.ClosureDates = []string{"2028-01-02"} },
		"closure malformed":   func(p *ProposeRailCalendarParams) { p.ClosureDates = []string{"2027-6-1"} },
		"no evidence":         func(p *ProposeRailCalendarParams) { p.EvidenceRef = " " },
		"no reason":           func(p *ProposeRailCalendarParams) { p.Reason = "" },
		"no request key":      func(p *ProposeRailCalendarParams) { p.RequestKey = "" },
		"no proposer":         func(p *ProposeRailCalendarParams) { p.ProposedBy = "" },
		"always with cut-off": func(p *ProposeRailCalendarParams) {
			p.Availability = RailAlways
			p.HolidayCalendarCode, p.HolidayCalendarVersion, p.HolidayCalendarDigest = "", 0, ""
		},
		"always with calendar": func(p *ProposeRailCalendarParams) { p.Availability = RailAlways; p.CutoffTime = "" },
	} {
		q := validParams()
		mut(&q)
		q.Normalize()
		if err := q.Validate(); !errors.Is(err, ErrRailProfileInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	always := validParams()
	always.Availability, always.CutoffTime, always.HolidayCalendarCode, always.HolidayCalendarVersion, always.HolidayCalendarDigest = RailAlways, "", "", 0, ""
	always.Normalize()
	if err := always.Validate(); err != nil {
		t.Errorf("a 24/7 rail: %v", err)
	}
	if err := always.ValidateSnapshot(nil); err != nil {
		t.Errorf("%v", err)
	}
	if err := always.ValidateSnapshot(snap2027()); !errors.Is(err, ErrRailProfileInvalid) {
		t.Errorf("%v", err)
	}
}

func TestRailSnapshotMustBeThePinnedVersionAndCoverTheWindow(t *testing.T) {
	p := validParams()
	p.Normalize()
	if err := p.ValidateSnapshot(snap2027()); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*HolidayCalendarSnapshot){
		"other digest":         func(s *HolidayCalendarSnapshot) { s.ContentDigest = "sha256:other" },
		"other version":        func(s *HolidayCalendarSnapshot) { s.Version = 4 },
		"other calendar":       func(s *HolidayCalendarSnapshot) { s.CalendarCode = "GB-SCT" },
		"version starts later": func(s *HolidayCalendarSnapshot) { s.EffectiveFrom = "2027-02-01" },
		"no holidays":          func(s *HolidayCalendarSnapshot) { s.Holidays = nil },
		"holidays end a year early": func(s *HolidayCalendarSnapshot) {
			s.Holidays = []SnapshotHoliday{{Date: "2026-12-25", Name: "Christmas Day"}}
		},
		"duplicate weekend day": func(s *HolidayCalendarSnapshot) { s.WeekendDays = []int{6, 6} },
		"weekend day 7":         func(s *HolidayCalendarSnapshot) { s.WeekendDays = []int{7} },
		"no business day":       func(s *HolidayCalendarSnapshot) { s.WeekendDays = []int{0, 1, 2, 3, 4, 5, 6} },
		"malformed holiday":     func(s *HolidayCalendarSnapshot) { s.Holidays[0].Date = "2027-5-3" },
		"malformed observed":    func(s *HolidayCalendarSnapshot) { s.Holidays[1].ObservedDate = "Monday" },
	} {
		s := snap2027()
		mut(s)
		if err := p.ValidateSnapshot(s); !errors.Is(err, ErrHolidayCalendarMismatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := p.ValidateSnapshot(nil); !errors.Is(err, ErrHolidayCalendarMismatch) {
		t.Errorf("no snapshot: %v", err)
	}
	// a holiday observed in the window's year covers it even if its own date is the year before
	s := snap2027()
	s.Holidays = []SnapshotHoliday{{Date: "2026-12-26", Name: "Boxing Day", ObservedDate: "2027-12-28"}}
	if err := p.ValidateSnapshot(s); err != nil {
		t.Errorf("%v", err)
	}
}

func TestRailContentDigest(t *testing.T) {
	p := validParams()
	p.Normalize()
	a := RailContentDigest(p, snap2027())
	if !strings.HasPrefix(a, "v1:sha256:") || len(a) != len("v1:sha256:")+64 {
		t.Fatal(a)
	}
	s := snap2027()
	s.Holidays[0], s.Holidays[1] = s.Holidays[1], s.Holidays[0]
	s.WeekendDays = []int{6, 0}
	q := p
	q.ClosureDates = []string{"2027-06-01", "2027-03-01"}
	if RailContentDigest(q, s) != a {
		t.Error("order changes nothing")
	}
	for name, mut := range map[string]func(*ProposeRailCalendarParams, *HolidayCalendarSnapshot){
		"cut-off":      func(p *ProposeRailCalendarParams, _ *HolidayCalendarSnapshot) { p.CutoffTime = "15:31" },
		"guarantee":    func(p *ProposeRailCalendarParams, _ *HolidayCalendarSnapshot) { p.ValueDateGuaranteed = false },
		"closure":      func(p *ProposeRailCalendarParams, _ *HolidayCalendarSnapshot) { p.ClosureDates = nil },
		"window":       func(p *ProposeRailCalendarParams, _ *HolidayCalendarSnapshot) { p.EffectiveTo = "2027-12-30" },
		"holiday":      func(_ *ProposeRailCalendarParams, s *HolidayCalendarSnapshot) { s.Holidays = s.Holidays[:1] },
		"ref10 digest": func(_ *ProposeRailCalendarParams, s *HolidayCalendarSnapshot) { s.ContentDigest = "sha256:y" },
		"timezone":     func(p *ProposeRailCalendarParams, _ *HolidayCalendarSnapshot) { p.Timezone = "Europe/Dublin" },
		"supersedes":   func(p *ProposeRailCalendarParams, _ *HolidayCalendarSnapshot) { p.SupersedesProfileID = "p0" },
	} {
		q, s := p, snap2027()
		mut(&q, s)
		if RailContentDigest(q, s) == a {
			t.Errorf("%s does not change the digest", name)
		}
	}
	if RailContentDigest(p, nil) == a {
		t.Error("the snapshot is part of the digest")
	}
}

func TestDecideRailDateResolvesTheProfile(t *testing.T) {
	now := at("2027-01-06T09:00:00Z")
	p := *londonProfile()
	for _, c := range []struct {
		name      string
		covering  []RailCalendarProfile
		anyActive bool
		reason    string
	}{
		{"none at all", nil, false, RailReasonCalendarUnknown},
		{"others, not this date", nil, true, RailReasonDateNotCovered},
		{"two", []RailCalendarProfile{p, p}, true, RailReasonCalendarAmbiguous},
		{"one", []RailCalendarProfile{p}, true, ""},
	} {
		d, err := DecideRailDate(c.covering, c.anyActive, "BANKGB2L", "GBP", "2027-01-06", now)
		if err != nil || d.Reason != c.reason || d.Eligible != (c.reason == "") || d.BankID != "BANKGB2L" || d.CurrencyCode != "GBP" || d.ExecutionDate != "2027-01-06" {
			t.Errorf("%s: %+v %v", c.name, d, err)
		}
	}
	if _, err := DecideRailDate(nil, false, "B", "GBP", "06-01-2027", now); !errors.Is(err, ErrRailDateInvalid) {
		t.Errorf("%v", err)
	}
}
