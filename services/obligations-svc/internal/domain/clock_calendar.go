package domain

import "time"

// LEG-12 Corporate Obligation Calendar: a read over the deadline clocks.
//
// A clock already carries the whole provenance LEG-12 asks for (rule, calendar version, unadjusted date,
// trigger, owners, evidence), so the calendar adds no state. It lists clocks by when they fall due, and splits
// the running ones into upcoming and overdue at a given instant.

const (
	// CalendarViewUpcoming is a running clock whose due instant has not passed.
	CalendarViewUpcoming = "upcoming"
	// CalendarViewOverdue is a running clock whose due instant has passed.
	CalendarViewOverdue = "overdue"
)

// CalendarFilter selects clocks of one legal entity by due instant.
type CalendarFilter struct {
	LegalEntityID string
	// View is "", CalendarViewUpcoming or CalendarViewOverdue.
	View       string
	ClockClass ClockClass
	// DueFrom is inclusive and DueBefore exclusive; either may be nil.
	DueFrom   *time.Time
	DueBefore *time.Time
	Limit     int
	// After* is the keyset cursor on (due_at, clock_id).
	AfterDueAt *time.Time
	AfterID    string
}
