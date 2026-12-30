package domain

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// railNow is 05:00 UTC on 2027-01-04: the 4th is today from UTC-5 eastwards, the 3rd still today west of UTC-5.
var railNow = time.Date(2027, 1, 4, 5, 0, 0, 0, time.UTC)

func railOK() *RailEligibility {
	return &RailEligibility{Eligible: true, BankIdentifier: "BANK01", CurrencyCode: "USD", ExecutionDate: "2027-01-04", LocalDate: "2027-01-04",
		DueToday: true, ValueDateGuaranteed: true, ProfileID: "p-1", ProfileDigest: "v1:sha256:aa"}
}

func TestCheckRailEligibility(t *testing.T) {
	want := RailCalendarEvidence{ProfileID: "p-1", ProfileDigest: "v1:sha256:aa"}
	for name, tc := range map[string]struct {
		edit   func(d *RailEligibility)
		nilAns bool
		dueNow bool
		date   string // asked about; default 2027-01-04
		err    error
		msg    string
	}{
		"eligible, due today, release":       {dueNow: true},
		"eligible, approval":                 {},
		"a future date is fine for approval": {edit: func(d *RailEligibility) { d.DueToday = false; d.LocalDate = "2027-01-03" }},
		"a future date is not released now": {edit: func(d *RailEligibility) { d.DueToday = false; d.LocalDate = "2027-01-03" }, dueNow: true,
			err: ErrRailNotDueToday, msg: "today there is 2027-01-03"},
		// TR-15b4c: the rail's today must hold together
		"no local date":           {edit: func(d *RailEligibility) { d.LocalDate = "" }, err: ErrRailCalendarUnavailable, msg: "the rail's today"},
		"unreadable local date":   {edit: func(d *RailEligibility) { d.LocalDate = "04/01/2027" }, err: ErrRailCalendarUnavailable},
		"the rail's clock is off": {edit: func(d *RailEligibility) { d.DueToday = false; d.LocalDate = "2027-01-02" }, err: ErrRailCalendarUnavailable},
		"eligible, but past rail-local": {date: "2027-01-03", edit: func(d *RailEligibility) { d.ExecutionDate = "2027-01-03"; d.DueToday = false },
			err: ErrRailCalendarUnavailable},
		"due today on another day":         {edit: func(d *RailEligibility) { d.LocalDate = "2027-01-03" }, dueNow: true, err: ErrRailCalendarUnavailable},
		"not due on its own day, release":  {edit: func(d *RailEligibility) { d.DueToday = false }, dueNow: true, err: ErrRailCalendarUnavailable},
		"not due on its own day, approval": {edit: func(d *RailEligibility) { d.DueToday = false }, err: ErrRailCalendarUnavailable},
		"no answer":                        {nilAns: true, err: ErrRailCalendarUnavailable},
		"about another bank":               {edit: func(d *RailEligibility) { d.BankIdentifier = "BANK02" }, err: ErrRailCalendarUnavailable, msg: "not about BANK01 USD on 2027-01-04"},
		"about another currency":           {edit: func(d *RailEligibility) { d.CurrencyCode = "EUR" }, err: ErrRailCalendarUnavailable},
		"about another date":               {edit: func(d *RailEligibility) { d.ExecutionDate = "2027-01-05" }, err: ErrRailCalendarUnavailable},
		"an unrecognised refusal":          {edit: func(d *RailEligibility) { d.Eligible = false; d.Reason = "maybe_later" }, err: ErrRailCalendarUnavailable, msg: `"maybe_later"`},
		"a refusal with no reason":         {edit: func(d *RailEligibility) { d.Eligible = false; d.Reason = "" }, err: ErrRailCalendarUnavailable},
		"eligible, no profile":             {edit: func(d *RailEligibility) { d.ProfileID = "" }, err: ErrRailCalendarUnavailable, msg: "names no certified profile"},
		"eligible, no digest":              {edit: func(d *RailEligibility) { d.ProfileDigest = "" }, err: ErrRailCalendarUnavailable},
		"eligible, a blank profile":        {edit: func(d *RailEligibility) { d.ProfileID = "  " }, err: ErrRailCalendarUnavailable},
		"not guaranteed, approval":         {edit: func(d *RailEligibility) { d.ValueDateGuaranteed = false }, err: ErrValueDateNotGuaranteed},
		// the guarantee is checked before the date, so a non-guaranteed rail is never released on any day
		"not guaranteed, not due, release": {edit: func(d *RailEligibility) {
			d.ValueDateGuaranteed = false
			d.DueToday = false
			d.LocalDate = "2027-01-03"
		}, dueNow: true, err: ErrValueDateNotGuaranteed},
	} {
		t.Run(name, func(t *testing.T) {
			d := railOK()
			if tc.edit != nil {
				tc.edit(d)
			}
			if tc.nilAns {
				d = nil
			}
			date := "2027-01-04"
			if tc.date != "" {
				date = tc.date
			}
			got, err := CheckRailEligibility(d, "BANK01", "USD", date, tc.dueNow, railNow)
			if tc.err == nil {
				if err != nil || got != want {
					t.Fatalf("got %+v %v, want %+v", got, err, want)
				}
				return
			}
			if !errors.Is(err, tc.err) || got.Bound() {
				t.Fatalf("got %+v %v, want %v and no evidence", got, err, tc.err)
			}
			if tc.msg != "" && !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("message %q lacks %q", err, tc.msg)
			}
		})
	}
}

// Every reason banking-connector-svc refuses with comes back as that reason, with its detail, and never as eligible.
func TestCheckRailEligibility_Refusals(t *testing.T) {
	for _, reason := range []string{"calendar_unknown", "calendar_ambiguous", "date_not_covered", "date_in_past", "non_business_day", "cutoff_passed", "cutoff_unresolvable"} {
		for _, dueNow := range []bool{false, true} {
			d := railOK()
			d.Eligible, d.Reason, d.Detail = false, reason, "why "+reason
			got, err := CheckRailEligibility(d, "BANK01", "USD", "2027-01-04", dueNow, railNow)
			var r *RailDateRefusal
			if !errors.Is(err, ErrRailDateRefused) || !errors.As(err, &r) || r.Reason != reason || got.Bound() {
				t.Fatalf("%s: %+v %v", reason, got, err)
			}
			if code := RailRefusalCode(err); code != "rail_"+reason {
				t.Fatalf("%s: code %q", reason, code)
			}
			if !strings.Contains(err.Error(), "why "+reason) {
				t.Fatalf("%s: detail lost: %v", reason, err)
			}
		}
	}
}

func TestRailDateRefusal_Error(t *testing.T) {
	base := ErrRailDateRefused.Error() + ": non_business_day"
	for _, tc := range []struct {
		r    RailDateRefusal
		want string
	}{
		{RailDateRefusal{Reason: "non_business_day"}, base},
		{RailDateRefusal{Reason: "non_business_day", NonBusiness: "WEEKEND"}, base + " (WEEKEND)"},
		{RailDateRefusal{Reason: "non_business_day", NonBusiness: "HOLIDAY", HolidayName: "New Year"}, base + " (HOLIDAY: New Year)"},
		{RailDateRefusal{Reason: "non_business_day", NonBusiness: "HOLIDAY", HolidayName: "New Year", Detail: "closed"}, base + " (HOLIDAY: New Year); closed"},
		{RailDateRefusal{Reason: "non_business_day", HolidayName: "orphan"}, base}, // a holiday name only with its kind
	} {
		r := tc.r
		if got := r.Error(); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestRailRefusalCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&RailDateRefusal{Reason: "cutoff_passed"}, "rail_cutoff_passed"},
		{fmt.Errorf("wrapped: %w", &RailDateRefusal{Reason: "date_in_past"}), "rail_date_in_past"},
		{&RailDateRefusal{Reason: "made_up"}, "rail_date_refused"}, // never a code the calendar did not give
		{ErrRailDateRefused, "rail_date_refused"},
		{errors.New("other"), "rail_date_refused"},
	} {
		if got := RailRefusalCode(tc.err); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestRailCalendarEvidence_Bound(t *testing.T) {
	for _, tc := range []struct {
		e    RailCalendarEvidence
		want bool
	}{
		{RailCalendarEvidence{"p", "d"}, true},
		{RailCalendarEvidence{}, false},
		{RailCalendarEvidence{ProfileID: "p"}, false},
		{RailCalendarEvidence{ProfileDigest: "d"}, false},
		{RailCalendarEvidence{" ", "d"}, false},
		{RailCalendarEvidence{"p", "\t"}, false},
	} {
		if got := tc.e.Bound(); got != tc.want {
			t.Errorf("%+v: got %v", tc.e, got)
		}
	}
}

func TestTreasuryTransfer_RailEvidence(t *testing.T) {
	tr := TreasuryTransfer{ApprovalRailProfileID: "a", ApprovalRailProfileDigest: "ad", DispatchRailProfileID: "d", DispatchRailProfileDigest: "dd"}
	if tr.ApprovalRail() != (RailCalendarEvidence{"a", "ad"}) || tr.DispatchRail() != (RailCalendarEvidence{"d", "dd"}) {
		t.Fatalf("%+v %+v", tr.ApprovalRail(), tr.DispatchRail())
	}
}
