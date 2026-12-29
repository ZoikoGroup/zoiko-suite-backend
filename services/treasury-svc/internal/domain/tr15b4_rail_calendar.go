package domain

// Rail calendar checks at approval and dispatch (tracker TR-15b4b; CTO directive ZS-FIN-CTO-003 Q4; SPEC_DEVIATIONS B54).
//
// Q4: "Before a certified versioned bank/rail calendar exists, allow drafts only, never real dispatch. Banking-connector-svc
// owns timezone, holidays, cut-offs, value-date eligibility ... Check at approval and dispatch. Distinguish requested value
// date from execution date; some rails cannot guarantee value date." Acceptance: "Unknown calendar, stale profile,
// unsupported date, holiday or missed deadline refuses; no silent roll forward."
//
// treasury-svc does not decide any of this itself: it asks banking-connector-svc's eligibility check (banking B19) for
// the paying bank (the source account's bank identifier), the transfer's currency and its value date, and acts on the
// answer. A transfer executes on its requested value date and nowhere else; it is approved only when the rail can
// execute on that date and guarantees it as the value date, and released only on that date, rail-local, before the
// rail's cut-off.

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrRailCalendarUnavailable: banking-connector-svc could not be asked, or answered something that is not a decision
	// about the question asked. Nothing is approved or released (fail closed).
	ErrRailCalendarUnavailable = errorString("the bank and rail calendar could not be checked; nothing is approved or released")
	// ErrRailDateRefused: the certified calendar refuses the value date (unknown or stale calendar, past date, closure,
	// weekend, holiday, passed or unresolvable cut-off). Its RailDateRefusal names why. The date is never moved.
	ErrRailDateRefused = errorString("the bank and rail calendar refuses the transfer's value date")
	// ErrRailNotDueToday: the date is eligible, but it is not today in the rail's time zone, so the payment is not
	// released now (a future date is eligible for approval, not for sending).
	ErrRailNotDueToday = errorString("the transfer's value date is not today in the rail's time zone; it is released on that date")
	// ErrValueDateNotGuaranteed: the rail cannot guarantee the requested value date. Until Treasury decides how such a
	// payment may go (Q4: "some rails cannot guarantee value date"), it is neither approved nor released.
	ErrValueDateNotGuaranteed = errorString("the bank's rail does not guarantee the requested value date; the transfer is not approved or released on it")
	// ErrRailCalendarNotBound: the transfer's approval recorded no rail calendar (approved before TR-15b4b, or written
	// around the service). It needs a new approval.
	ErrRailCalendarNotBound = errorString("the transfer's approval recorded no bank and rail calendar; it needs a new approval")
)

// Refusal reasons banking-connector-svc answers (banking B19). A reason outside this set is not trusted as a decision.
var railRefusalReasons = map[string]bool{
	"calendar_unknown": true, "calendar_ambiguous": true, "date_not_covered": true, "date_in_past": true,
	"non_business_day": true, "cutoff_passed": true, "cutoff_unresolvable": true,
}

// RailEligibility is banking-connector-svc's decision for one bank, currency and execution date, at the time it answered.
type RailEligibility struct {
	Eligible            bool   `json:"eligible"`
	Reason              string `json:"reason,omitempty"`
	NonBusiness         string `json:"non_business,omitempty"`
	HolidayName         string `json:"holiday_name,omitempty"`
	Detail              string `json:"detail,omitempty"`
	BankIdentifier      string `json:"bank_identifier"`
	CurrencyCode        string `json:"currency_code"`
	ExecutionDate       string `json:"execution_date"`
	LocalDate           string `json:"local_date,omitempty"`
	DueToday            bool   `json:"due_today"`
	ValueDateGuaranteed bool   `json:"value_date_guaranteed"`
	ProfileID           string `json:"profile_id,omitempty"`
	ProfileDigest       string `json:"profile_digest,omitempty"`
}

// RailCalendarEvidence is the certified profile a check relied on: what an approval or a release binds.
type RailCalendarEvidence struct {
	ProfileID     string `json:"profile_id"`
	ProfileDigest string `json:"profile_digest"`
}

// Bound reports whether both halves are present (non-blank, as migration 000039 requires).
func (e RailCalendarEvidence) Bound() bool {
	return strings.TrimSpace(e.ProfileID) != "" && strings.TrimSpace(e.ProfileDigest) != ""
}

// RailDateRefusal is ErrRailDateRefused with the calendar's reason and detail.
type RailDateRefusal struct {
	Reason, NonBusiness, HolidayName, Detail string
}

func (e *RailDateRefusal) Error() string {
	s := fmt.Sprintf("%s: %s", ErrRailDateRefused, e.Reason)
	if e.NonBusiness != "" {
		s += " (" + e.NonBusiness
		if e.HolidayName != "" {
			s += ": " + e.HolidayName
		}
		s += ")"
	}
	if e.Detail != "" {
		s += "; " + e.Detail
	}
	return s
}

func (e *RailDateRefusal) Is(target error) bool { return target == ErrRailDateRefused }

// CheckRailEligibility turns the calendar's answer into treasury's decision for an approval (dueNow=false) or a release
// (dueNow=true), at now, and returns the profile relied on. An answer that is not about the question asked, that is
// eligible without naming its profile, or whose rail-local today does not fit (TR-15b4c), is no answer.
func CheckRailEligibility(d *RailEligibility, bankIdentifier, currencyCode, executionDate string, dueNow bool, now time.Time) (RailCalendarEvidence, error) {
	if d == nil || d.BankIdentifier != bankIdentifier || d.CurrencyCode != currencyCode || d.ExecutionDate != executionDate {
		return RailCalendarEvidence{}, fmt.Errorf("%w: the answer is not about %s %s on %s", ErrRailCalendarUnavailable, bankIdentifier, currencyCode, executionDate)
	}
	if !d.Eligible {
		if !railRefusalReasons[d.Reason] {
			return RailCalendarEvidence{}, fmt.Errorf("%w: unrecognised refusal %q", ErrRailCalendarUnavailable, d.Reason)
		}
		return RailCalendarEvidence{}, &RailDateRefusal{Reason: d.Reason, NonBusiness: d.NonBusiness, HolidayName: d.HolidayName, Detail: d.Detail}
	}
	ev := RailCalendarEvidence{ProfileID: d.ProfileID, ProfileDigest: d.ProfileDigest}
	if !ev.Bound() {
		return RailCalendarEvidence{}, fmt.Errorf("%w: an eligible answer names no certified profile", ErrRailCalendarUnavailable)
	}
	// TR-15b4c: the rail's today decides whether the date is due, so it must hold together: a real date that is today
	// somewhere by this service's clock (else the two clocks disagree), not after the date (an eligible date is not
	// past), and due_today exactly when it is the date.
	if !IsTodaySomewhere(d.LocalDate, now) || d.LocalDate > executionDate || d.DueToday != (d.LocalDate == executionDate) {
		return RailCalendarEvidence{}, fmt.Errorf("%w: the rail's today %q does not fit an eligible answer for %s at %s", ErrRailCalendarUnavailable,
			d.LocalDate, executionDate, now.UTC().Format(time.RFC3339))
	}
	if !d.ValueDateGuaranteed {
		return RailCalendarEvidence{}, ErrValueDateNotGuaranteed
	}
	if dueNow && !d.DueToday {
		return RailCalendarEvidence{}, fmt.Errorf("%w (today there is %s)", ErrRailNotDueToday, d.LocalDate)
	}
	return ev, nil
}

// RailRefusalCode is the problem code of a refusal: rail_<reason> for a calendar refusal.
func RailRefusalCode(err error) string {
	var r *RailDateRefusal
	if errors.As(err, &r) && railRefusalReasons[r.Reason] {
		return "rail_" + r.Reason
	}
	return "rail_date_refused"
}
