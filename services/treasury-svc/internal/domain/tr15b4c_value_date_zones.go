package domain

// A value date is a day in the paying rail's own time zone (tracker TR-15b4c; CTO directive ZS-FIN-CTO-003 Q3, Q4;
// SPEC_DEVIATIONS B55).
//
// Q4: "Banking-connector-svc owns timezone, holidays, cut-offs, value-date eligibility ... Check at approval and
// dispatch." Q3: "Manual distinct executor releases only within certified dispatch window." So whether a date is today,
// past or still ahead is the rail calendar's answer (its local date), not treasury's UTC day. What treasury still
// decides alone, before asking anything, is the bound no time zone crosses: civil time in use runs from UTC-12 to
// UTC+14, so a date is today somewhere from 00:00 at UTC+14 until 24:00 at UTC-12 (50 hours).

import "time"

const (
	// FirstZoneOffset is the offset of the zone that reaches a date first (Pacific/Kiritimati, UTC+14).
	FirstZoneOffset = 14 * time.Hour
	// LastZoneOffset is the offset of the zone that leaves a date last (Etc/GMT+12, UTC-12).
	LastZoneOffset = -12 * time.Hour
)

// dateAt is t's calendar date at a fixed UTC offset, as a UTC midnight.
func dateAt(t time.Time, offset time.Duration) time.Time { return UTCDate(t.UTC().Add(offset)) }

// ValueDatePassedEverywhere reports whether valueDate (YYYY-MM-DD) is before today in every time zone in use, so no
// rail can still execute on it. A transfer without one (created before TR-15) has none to pass; an unreadable one has
// passed (it is not executable).
func ValueDatePassedEverywhere(valueDate string, now time.Time) bool {
	if valueDate == "" {
		return false
	}
	d, err := time.Parse(time.DateOnly, valueDate)
	return err != nil || d.Before(dateAt(now, LastZoneOffset))
}

// ValueDateNotReachedAnywhere reports whether valueDate (YYYY-MM-DD) is after today in every time zone in use, so no
// rail can execute on it yet. A transfer without one (created before TR-15) is for immediate execution.
func ValueDateNotReachedAnywhere(valueDate string, now time.Time) bool {
	if valueDate == "" {
		return false
	}
	d, err := time.Parse(time.DateOnly, valueDate)
	return err == nil && d.After(dateAt(now, FirstZoneOffset))
}

// IsTodaySomewhere reports whether date (YYYY-MM-DD) is today in some time zone in use at now: what a rail calendar's
// local date must be if its clock and this service's agree.
func IsTodaySomewhere(date string, now time.Time) bool {
	d, err := time.Parse(time.DateOnly, date)
	return err == nil && !d.Before(dateAt(now, LastZoneOffset)) && !d.After(dateAt(now, FirstZoneOffset))
}
