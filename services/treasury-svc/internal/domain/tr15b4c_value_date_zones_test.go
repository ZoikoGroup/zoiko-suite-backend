package domain

import (
	"testing"
	"time"
)

// A date is today somewhere from 00:00 at UTC+14 (10:00 UTC the day before) until 24:00 at UTC-12 (12:00 UTC the day
// after); outside that, no rail anywhere is on it.
func TestTR15b4c_TheZoneBounds(t *testing.T) {
	const v = "2027-03-10"
	at := func(day, h, m, s int) time.Time { return time.Date(2027, 3, day, h, m, s, 0, time.UTC) }
	for _, c := range []struct {
		name                     string
		now                      time.Time
		passed, notReached, here bool
	}{
		{"two days before", at(8, 12, 0, 0), false, true, false},
		{"just before Kiritimati reaches it", at(9, 9, 59, 59), false, true, false},
		{"Kiritimati reaches it", at(9, 10, 0, 0), false, false, true},
		{"the UTC day", at(10, 12, 0, 0), false, false, true},
		{"UTC has left it", at(11, 0, 0, 0), false, false, true},
		{"its last second at UTC-12", at(11, 11, 59, 59), false, false, true},
		{"UTC-12 has left it", at(11, 12, 0, 0), true, false, false},
		{"read in another zone", time.Date(2027, 3, 11, 13, 0, 0, 0, time.FixedZone("CET", 3600)), true, false, false}, // 12:00 UTC
	} {
		if got := ValueDatePassedEverywhere(v, c.now); got != c.passed {
			t.Errorf("%s: passed %v", c.name, got)
		}
		if got := ValueDateNotReachedAnywhere(v, c.now); got != c.notReached {
			t.Errorf("%s: not reached %v", c.name, got)
		}
		if got := IsTodaySomewhere(v, c.now); got != c.here {
			t.Errorf("%s: today somewhere %v", c.name, got)
		}
	}
}

func TestTR15b4c_TheZoneBoundsOfOddDates(t *testing.T) {
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		date                     string
		passed, notReached, here bool
	}{
		{"", false, false, false},         // before TR-15: none to pass, for immediate execution, and not a rail's today
		{"garbage", true, false, false},   // unreadable: passed (not executable), and not a today
		{"2027-3-10", true, false, false}, // not YYYY-MM-DD
		{"2026-03-10", true, false, false},
		{"2099-01-01", false, true, false},
	} {
		if got := ValueDatePassedEverywhere(c.date, now); got != c.passed {
			t.Errorf("%q: passed %v", c.date, got)
		}
		if got := ValueDateNotReachedAnywhere(c.date, now); got != c.notReached {
			t.Errorf("%q: not reached %v", c.date, got)
		}
		if got := IsTodaySomewhere(c.date, now); got != c.here {
			t.Errorf("%q: today somewhere %v", c.date, got)
		}
	}
}
