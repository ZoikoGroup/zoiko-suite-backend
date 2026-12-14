package domain

import (
	"strings"
	"testing"
	"time"
)

func d(s string) time.Time { t, _ := time.Parse("2006-01-02", s); return t }

func TestWorkingDaysUntil(t *testing.T) {
	// 2026-12-07 is a Monday.
	cases := []struct {
		now, start string
		want       int
	}{
		{"2026-12-07", "2026-12-07", 0}, // starts today
		{"2026-12-07", "2026-12-06", 0}, // already past
		{"2026-12-07", "2026-12-08", 1},
		{"2026-12-07", "2026-12-09", 2}, // Mon -> Wed
		{"2026-12-10", "2026-12-14", 2}, // Thu -> next Mon: Fri and Mon
		{"2026-12-11", "2026-12-14", 1}, // Fri -> Mon: only Mon
		{"2026-12-12", "2026-12-14", 1}, // Sat -> Mon
		{"2026-12-07", "2026-12-12", 4}, // start on a Saturday: Tue..Fri
		{"2026-12-07", "2026-12-21", 10},
	}
	for _, c := range cases {
		if got := WorkingDaysUntil(d(c.now), d(c.start), "UTC"); got != c.want {
			t.Errorf("%s -> %s: got %d want %d", c.now, c.start, got, c.want)
		}
	}
}

func TestWorkingDaysUseTheActionsOwnCalendarDay(t *testing.T) {
	// 23:30 UTC on Sunday is already Monday in Auckland: starting Monday is today there.
	now := time.Date(2026, 12, 6, 23, 30, 0, 0, time.UTC)
	start := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	if got := WorkingDaysUntil(now, start, "Pacific/Auckland"); got != 0 {
		t.Fatalf("got %d", got)
	}
	// An unknown zone falls back to UTC rather than failing the sweep.
	if got := WorkingDaysUntil(d("2026-12-07"), d("2026-12-09"), "Not/AZone"); got != 2 {
		t.Fatalf("got %d", got)
	}
}

func TestNoticesCarryIdentifiersAndCodesOnly(t *testing.T) {
	code := "WORKER_NOT_FOUND"
	h := Handoff{HandoffID: "h-1234567890", ActionID: "aaaaaaaa-bbbb", TenantID: "T", LegalEntityID: "E", RequestedBy: "ann", Attempts: 2, ReasonCode: &code}
	n := HandoffRejectedNotice(h, "c1")
	if n.RecipientPrincipalID != "ann" || n.Key != "handoff-rejected:h-1234567890:2" || n.Kind != NotifyHandoffRejected {
		t.Fatalf("%+v", n)
	}
	if !strings.Contains(n.Body, "WORKER_NOT_FOUND") || !strings.Contains(n.Body, "aaaaaaaa") || strings.Contains(n.Body, "bbbb") {
		t.Fatalf("body must carry the code and a short action ref only: %s", n.Body)
	}
	// A retry is a new attempt and so a new notice.
	h.Attempts = 3
	if HandoffRejectedNotice(h, "c1").Key == n.Key {
		t.Fatal("each attempt needs its own key")
	}
	a := Action{ActionID: "act-1", TenantID: "T", LegalEntityID: "E", SourceRef: "req-123456789"}
	e := LeaveEscalationNotice(a, "hr-contact", d("2026-12-10"), 2)
	if e.Key != "leave-escalation:act-1" || e.RecipientPrincipalID != "hr-contact" || !strings.Contains(e.Body, "2026-12-10") || !strings.Contains(e.Body, "req-1234") {
		t.Fatalf("%+v", e)
	}
}
