package handler_test

// Tracker TR-15b4c (CTO directive ZS-FIN-CTO-003 Q3, Q4; SPEC_DEVIATIONS B55): a transfer's value date is a day in the
// paying rail's own time zone. The calendar's today decides approval and release; treasury refuses without asking only a
// date no time zone is on.

import (
	"context"
	"net/http"
	"testing"
	"time"
	_ "time/tzdata" // the rails' zones, whatever the machine has

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// zonedRail answers as banking-connector-svc does for a guaranteed 24/7 rail in loc at the handler's clock: before the
// rail's today is date_in_past, its today is due, later is eligible and not due.
type zonedRail struct {
	loc   *time.Location
	now   time.Time
	asked int
}

func (z *zonedRail) RailEligibility(_ context.Context, _, _, bank, ccy, date string) (*domain.RailEligibility, error) {
	z.asked++
	today := z.now.In(z.loc).Format(time.DateOnly)
	d := &domain.RailEligibility{Eligible: date >= today, BankIdentifier: bank, CurrencyCode: ccy, ExecutionDate: date, LocalDate: today,
		DueToday: date == today, ValueDateGuaranteed: true, ProfileID: "rp-" + z.loc.String(), ProfileDigest: "v1:sha256:z"}
	if !d.Eligible {
		d.Reason = "date_in_past"
	}
	return d, nil
}

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// tr15b4cRouter is the production wiring (the type register policy over the calendar) at a fixed instant.
func tr15b4cRouter(s *mockStore, rails handler.RailCalendar, now time.Time, tc handler.TransferClients) chi.Router {
	h := handler.New(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency()).
		WithDispatchPolicy(handler.NewTypeRegisterDispatchPolicy(s, rails)).WithRailCalendar(rails).WithClock(func() time.Time { return now })
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

const tr15b4cDate = "2099-06-15"

func tr15b4cReleasable(s *mockStore) {
	tr15b4Releasable(s)
	s.transfers["t1"].ValueDate = tr15b4cDate
}

func utc(day, h, m, sec int) time.Time { return time.Date(2099, 6, day, h, m, sec, 0, time.UTC) }

func TestTR15b4c_ReleaseOnTheRailsDay(t *testing.T) {
	for _, c := range []struct {
		name   string
		zone   string
		now    time.Time
		status int
		code   string
		asked  int
	}{
		// east of UTC: the 15th starts in Tokyo at 15:00 UTC on the 14th (the UTC day refused it until midnight UTC)
		{"Tokyo 08:30 on the 15th, UTC still the 14th", "Asia/Tokyo", utc(14, 23, 30, 0), http.StatusOK, "", 1},
		{"Tokyo 23:00 on the 14th", "Asia/Tokyo", utc(14, 14, 0, 0), http.StatusConflict, "execution_date_not_today", 1},
		{"not yet the 15th anywhere", "Asia/Tokyo", utc(14, 9, 59, 59), http.StatusConflict, "value_date_not_reached", 0},
		// west of UTC (EDT, UTC-4): the 15th lasts in New York until 04:00 UTC on the 16th (the UTC day refused it from midnight)
		{"New York 22:00 on the 15th, UTC already the 16th", "America/New_York", utc(16, 2, 0, 0), http.StatusOK, "", 1},
		{"New York 00:30 on the 16th", "America/New_York", utc(16, 4, 30, 0), http.StatusConflict, "rail_date_in_past", 1},
		{"the 15th has passed everywhere", "America/New_York", utc(16, 12, 0, 0), http.StatusConflict, "value_date_passed", 0},
		{"London on the UTC day", "Europe/London", utc(15, 12, 0, 0), http.StatusOK, "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newMockStore()
			tr15b4cReleasable(s)
			rails := &zonedRail{loc: zone(t, c.zone), now: c.now}
			clients := &capturingTransferClients{}
			code, e, body := tr15b4Do(t, tr15b4cRouter(s, rails, c.now, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", "executor-1")
			if code != c.status || (c.code != "" && e != c.code) || rails.asked != c.asked {
				t.Fatalf("%d %s (asked %d) %s, want %d %s (asked %d)", code, e, rails.asked, body, c.status, c.code, c.asked)
			}
			got := s.transfers["t1"]
			if c.status == http.StatusOK {
				if clients.lastFingerprint == "" || got.DispatchRail().ProfileID != "rp-"+c.zone || clients.lastExecutionDate.Format(time.DateOnly) != tr15b4cDate {
					t.Fatalf("released %+v, sent for %v", got, clients.lastExecutionDate)
				}
			} else if clients.lastFingerprint != "" || got.Status != domain.TransferApproved || got.DispatchRail().Bound() {
				t.Fatalf("a refused release moved on: %+v", got)
			}
		})
	}
}

func TestTR15b4c_ApprovalOnTheRailsDay(t *testing.T) {
	for _, c := range []struct {
		name   string
		zone   string
		now    time.Time
		status int
		code   string
		asked  int
	}{
		{"New York 22:00 on the 15th, UTC already the 16th", "America/New_York", utc(16, 2, 0, 0), http.StatusOK, "", 1},
		{"New York 00:30 on the 16th", "America/New_York", utc(16, 4, 30, 0), http.StatusConflict, "rail_date_in_past", 1},
		{"the 15th has passed everywhere", "America/New_York", utc(16, 12, 0, 0), http.StatusConflict, "value_date_passed", 0},
		{"a later date is approved before its day", "Asia/Tokyo", utc(14, 9, 0, 0), http.StatusOK, "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newMockStore()
			tr15b4Pending(s, tr15b4cDate)
			rails := &zonedRail{loc: zone(t, c.zone), now: c.now}
			code, e, body := tr15b4Do(t, tr15b4cRouter(s, rails, c.now, &mockTransferClients{}), http.MethodPost, "/v1/treasury/transfers/t1/approve", "checker-1")
			if code != c.status || (c.code != "" && e != c.code) || rails.asked != c.asked {
				t.Fatalf("%d %s (asked %d) %s, want %d %s (asked %d)", code, e, rails.asked, body, c.status, c.code, c.asked)
			}
			got := s.transfers["t1"]
			if bound := got.ApprovalRail().ProfileID == "rp-"+c.zone; bound != (c.status == http.StatusOK) || (got.Status == domain.TransferApproved) != bound {
				t.Fatalf("approval %+v", got)
			}
			// One instant: the store's backstop decides at the instant the calendar was asked at, not later.
			if c.status == http.StatusOK && !s.approvedAt.Equal(c.now) {
				t.Fatalf("the store decided at %v, the calendar was asked at %v", s.approvedAt, c.now)
			}
		})
	}
}

// A draft asks no calendar: a date still today somewhere is kept for the approval to decide, on create and on amend.
func TestTR15b4c_CreateKeepsADateStillTodaySomewhere(t *testing.T) {
	for _, c := range []struct {
		now  time.Time
		code int
	}{
		{utc(16, 5, 0, 0), http.StatusCreated},     // 17:00 on the 15th at UTC-12
		{utc(16, 11, 59, 59), http.StatusCreated},  // its last second there
		{utc(16, 12, 0, 0), http.StatusBadRequest}, // past everywhere
	} {
		s := newMockStore()
		seedTransferAccounts(s)
		rr := doTransferJSONRequest(t, tr15b4cRouter(s, &zonedRail{loc: time.UTC, now: c.now}, c.now, &mockTransferClients{}), http.MethodPost,
			"/v1/treasury/transfers", tr15Body(map[string]any{"value_date": tr15b4cDate}), "maker-1")
		if rr.Code != c.code || (rr.Code == http.StatusBadRequest && r3q1Code(rr.Body.String()) != "value_date_passed") {
			t.Fatalf("at %s: %d %s", c.now.Format(time.RFC3339), rr.Code, rr.Body.String())
		}

		// Amending a draft to the date: the same bound, at the handler's instant.
		s = newMockStore()
		seedTransferAccounts(s)
		s.transfers["t1"] = &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferDraft,
			SourceBankAccountID: "src-dec", TargetBankAccountID: "tgt-dec", Amount: "100", CurrencyCode: "USD",
			MakerPrincipalID: "maker-1", ValueDate: "2099-12-31", Purpose: "original"}
		want := c.code
		if want == http.StatusCreated {
			want = http.StatusOK
		}
		rr = doTransferJSONRequest(t, tr15b4cRouter(s, &zonedRail{loc: time.UTC, now: c.now}, c.now, &mockTransferClients{}), http.MethodPost,
			"/v1/treasury/transfers/t1/amend", tr15Body(map[string]any{"value_date": tr15b4cDate}), "maker-1")
		if rr.Code != want || (rr.Code == http.StatusBadRequest && r3q1Code(rr.Body.String()) != "value_date_passed") {
			t.Fatalf("amend at %s: %d %s", c.now.Format(time.RFC3339), rr.Code, rr.Body.String())
		}
		if moved := s.transfers["t1"].ValueDate == tr15b4cDate; moved != (want == http.StatusOK) {
			t.Fatalf("amend at %s: draft %+v", c.now.Format(time.RFC3339), s.transfers["t1"])
		}
	}
}

// The calendar's today is checked: an answer whose today does not fit is no answer (503), and nothing is released.
func TestTR15b4c_TheRailsTodayIsChecked(t *testing.T) {
	now := utc(15, 12, 0, 0)
	for name, edit := range map[string]func(d *domain.RailEligibility){
		"due today on another day":       func(d *domain.RailEligibility) { d.LocalDate = "2099-06-14" },
		"its clock two days off":         func(d *domain.RailEligibility) { d.DueToday, d.LocalDate = false, "2099-06-13" },
		"not due on its own day":         func(d *domain.RailEligibility) { d.DueToday = false },
		"eligible though past its today": func(d *domain.RailEligibility) { d.DueToday, d.LocalDate = false, "2099-06-16" },
		"no today at all":                func(d *domain.RailEligibility) { d.LocalDate = "" },
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr15b4cReleasable(s)
			rails := &fakeRails{answer: func(q railQuestion) (*domain.RailEligibility, error) {
				d := railAnswer(q, nil)
				d.LocalDate, d.DueToday = tr15b4cDate, true
				edit(d)
				return d, nil
			}}
			clients := &capturingTransferClients{}
			code, e, body := tr15b4Do(t, tr15b4cRouter(s, rails, now, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", "executor-1")
			if code != http.StatusServiceUnavailable || e != "rail_calendar_unavailable" || clients.lastFingerprint != "" || s.transfers["t1"].DispatchRail().Bound() {
				t.Fatalf("%d %s %s", code, e, body)
			}
		})
	}
}
