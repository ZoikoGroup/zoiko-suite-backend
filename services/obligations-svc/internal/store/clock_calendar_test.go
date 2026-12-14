package store_test

import (
	"context"
	"testing"
	"time"

	"zoiko.io/obligations-svc/internal/domain"
)

// The calendar orders by due instant, splits running clocks into upcoming and overdue at now (not by stored
// state), filters by window and class, pages by keyset, and never crosses a tenant or an entity.
func TestLEG12_ListCalendar(t *testing.T) {
	e := newClockEnv(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	_ = e.start(t, "past", now.Add(-48*time.Hour), domain.ClockClassHardLegal)
	_ = e.start(t, "soon", now.Add(48*time.Hour), domain.ClockClassRegulatory)
	later := e.start(t, "later", now.Add(30*24*time.Hour), domain.ClockClassHardLegal)

	// A PLANNED clock is not running, so it is neither upcoming nor overdue.
	if _, err := e.admin.Exec(context.Background(), `UPDATE obligation_clocks SET clock_state = 'PLANNED' WHERE clock_id = $1`, later.ClockID); err != nil {
		t.Fatalf("cannot make the clock PLANNED: %v", err)
	}

	ids := func(l []*domain.Clock) []string {
		var out []string
		for _, c := range l {
			out = append(out, c.ClockKey)
		}
		return out
	}
	le := e.obl.LegalEntityID
	list := func(f domain.CalendarFilter) []string {
		t.Helper()
		f.LegalEntityID, f.Limit = le, 50
		got, err := e.s.ListCalendar(e.ctx, f, now)
		if err != nil {
			t.Fatal(err)
		}
		return ids(got)
	}
	eq := func(name string, got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %v, want %v", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: got %v, want %v", name, got, want)
			}
		}
	}
	eq("all, by due date", list(domain.CalendarFilter{}), "past", "soon", "later")
	eq("upcoming", list(domain.CalendarFilter{View: domain.CalendarViewUpcoming}), "soon")
	eq("overdue", list(domain.CalendarFilter{View: domain.CalendarViewOverdue}), "past")
	eq("class", list(domain.CalendarFilter{ClockClass: domain.ClockClassRegulatory}), "soon")
	from, before := now, now.Add(7*24*time.Hour)
	eq("window", list(domain.CalendarFilter{DueFrom: &from, DueBefore: &before}), "soon")

	// Keyset paging walks the same order without repeats.
	page1, err := e.s.ListCalendar(e.ctx, domain.CalendarFilter{LegalEntityID: le, Limit: 2}, now)
	if err != nil || len(page1) != 2 {
		t.Fatalf("page 1: %v %d", err, len(page1))
	}
	page2, err := e.s.ListCalendar(e.ctx, domain.CalendarFilter{LegalEntityID: le, Limit: 2, AfterDueAt: &page1[1].DueAt, AfterID: page1[1].ClockID}, now)
	if err != nil || len(page2) != 1 || page2[0].ClockKey != "later" {
		t.Fatalf("page 2: %v %v", err, ids(page2))
	}

	// Another entity and another tenant see none of it.
	if got, _ := e.s.ListCalendar(e.ctx, domain.CalendarFilter{LegalEntityID: "00000000-0000-0000-0000-0000000000ee", Limit: 50}, now); len(got) != 0 {
		t.Fatalf("another entity: %d", len(got))
	}
	if got, _ := e.s.ListCalendar(tenantCtx(otherTenantID), domain.CalendarFilter{LegalEntityID: le, Limit: 50}, now); len(got) != 0 {
		t.Fatalf("another tenant: %d", len(got))
	}
}
