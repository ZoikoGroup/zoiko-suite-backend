package handler_test

// CTO directive ZS-FIN-CTO-003 P0 containment in treasury: as production is wired (no dispatch policy, no bank value
// dates), nothing is dispatched and no cross-entity journal is posted on BNK-07's status date.

import (
	"context"
	"encoding/json"

	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// productionRouter is the handler as cmd/server wires it today: no dispatch policy, no bank value dates.
func productionRouter(s *mockStore, tc handler.TransferClients) chi.Router {
	h := handler.New(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func r3Execute(t *testing.T, r chi.Router) (int, string, string) {
	t.Helper()
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	var body struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return rr.Code, body.Error, body.Detail
}

// Q1/Q4: with no type register and no certified calendar, an approved transfer due today is not sent, and nothing
// outside treasury is asked.
func TestR3_NothingIsDispatchedWithoutATypeAndACalendar(t *testing.T) {
	s := newMockStore()
	tr15Approved(s, time.Now().UTC().Format(time.DateOnly), "fund payroll")
	clients := &capturingTransferClients{}
	code, e, msg := r3Execute(t, productionRouter(s, clients))
	if code != http.StatusConflict || e != "transfer_type_required" || !strings.Contains(msg, "certified bank and rail calendar") {
		t.Fatalf("execute: %d %s %q", code, e, msg)
	}
	if clients.lastFingerprint != "" || len(s.liquidityChecks) != 0 {
		t.Fatal("a contained transfer reached the liquidity check or BNK-06")
	}
	if got := s.transfers["t1"]; got.Status != domain.TransferApproved || got.PaymentAttemptID != "" {
		t.Fatalf("transfer moved: %s %q", got.Status, got.PaymentAttemptID)
	}
}

// Q3: a forward-dated transfer is never sent early, whatever the policy says; on its date it is.
func TestR3_AForwardDatedTransferIsNotSentEarly(t *testing.T) {
	for name, router := range map[string]func(*mockStore, handler.TransferClients) chi.Router{
		"production": productionRouter,
		"permissive policy": func(s *mockStore, tc handler.TransferClients) chi.Router {
			return newTransferRouter(s, &mockAuthz{allowed: true}, tc)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			// TR-15b4c: not yet today in any time zone (UTC tomorrow already is, east of UTC, from 10:00 UTC; the calendar
			// decides that case: tr15b4c_day_boundaries_test.go)
			later := time.Now().UTC().AddDate(0, 0, 2).Format(time.DateOnly)
			tr15Approved(s, later, "fund payroll")
			clients := &capturingTransferClients{}
			code, e, _ := r3Execute(t, router(s, clients))
			if code != http.StatusConflict || e != "value_date_not_reached" || clients.lastFingerprint != "" || len(s.liquidityChecks) != 0 {
				t.Fatalf("execute: %d %s (sent %q, liquidity %v)", code, e, clients.lastFingerprint, s.liquidityChecks)
			}
		})
	}
	s := newMockStore()
	tr15Approved(s, time.Now().UTC().Format(time.DateOnly), "fund payroll")
	clients := &capturingTransferClients{}
	if code, e, _ := r3Execute(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients)); code != http.StatusOK || clients.lastFingerprint == "" {
		t.Fatalf("on its value date: %d %s", code, e)
	}
}

func TestValueDateNotReachedAnywhere(t *testing.T) {
	// 02:00 on the 22nd in IST is 20:30 on the 21st in UTC, 10:30 on the 22nd at UTC+14 (TR-15b4c: no longer the UTC day).
	now := time.Date(2026, 12, 22, 2, 0, 0, 0, time.FixedZone("IST", 19800))
	for date, want := range map[string]bool{"": false, "2026-12-20": false, "2026-12-21": false, "2026-12-22": false, "2026-12-23": true, "garbage": false} {
		if got := domain.ValueDateNotReachedAnywhere(date, now); got != want {
			t.Errorf("%q: %v", date, got)
		}
	}
}

// A policy that has no certified calendar for the route says so.
type refuseCalendar struct{}

func (refuseCalendar) CheckDispatch(context.Context, *domain.TreasuryTransfer, *domain.BankAccount, string, time.Time) (domain.RailCalendarEvidence, error) {
	return domain.RailCalendarEvidence{}, domain.ErrDispatchCutoffUnverified
}

func TestR3_APolicyRefusalIsItsOwnAnswer(t *testing.T) {
	s := newMockStore()
	tr15Approved(s, time.Now().UTC().Format(time.DateOnly), "fund payroll")
	h := handler.New(s, &mockAuthz{allowed: true}, &mockClients{}, &capturingTransferClients{}, nil, zap.NewNop(), defaultMockCurrency()).WithDispatchPolicy(refuseCalendar{})
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	if code, e, _ := r3Execute(t, r); code != http.StatusConflict || e != "cutoff_unverified" {
		t.Fatalf("execute: %d %s", code, e)
	}
}

// Q18 (TR-16b): a settled cross-entity transfer's journal is held: BNK-07's date is not a posting date. A journal
// general-ledger-svc already committed for it is still recorded.
func TestR3_TheJournalIsHeldWithoutABankValueDate(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s)
	tc := &periodRecorder{period: tr16bOpen}
	code, e, _ := r3Execute(t, productionRouter(s, tc))
	if code != http.StatusConflict || e != "bank_value_date_required" {
		t.Fatalf("execute: %d %s", code, e)
	}
	if len(tc.postedWith) != 0 || tc.resolveCall != 0 || len(tc.pairings) != 0 || tc.lookups != 1 {
		t.Fatalf("posted %v resolved %d paired %v lookups %d", tc.postedWith, tc.resolveCall, tc.pairings, tc.lookups)
	}
	if got := s.transfers["t1"]; got.Status != domain.TransferSubmitted || got.SourceJournalID != "" {
		t.Fatalf("transfer moved: %s %q", got.Status, got.SourceJournalID)
	}
	// Already committed in general-ledger-svc (before containment): recorded, not posted again.
	tc.found = "journal-earlier"
	if code, e, _ := r3Execute(t, productionRouter(s, tc)); code != http.StatusOK {
		t.Fatalf("recovery: %d %s", code, e)
	}
	if got := s.transfers["t1"]; got.SourceJournalID != "journal-earlier" || len(tc.postedWith) != 0 {
		t.Fatalf("recovery recorded %q, posted %v", got.SourceJournalID, tc.postedWith)
	}
	// The lookup failing is not a hold: it is an outage.
	s2 := newMockStore()
	tr16bSettled(s2)
	tc2 := &periodRecorder{period: tr16bOpen, lookupErr: domain.ErrGLServiceUnavailable}
	if code, e, _ := r3Execute(t, productionRouter(s2, tc2)); code != http.StatusServiceUnavailable || e != "dependency_unavailable" {
		t.Fatalf("lookup down: %d %s", code, e)
	}
}

// With an evidenced bank value date, the journal is posted on that date, not on BNK-07's.
type fixedValueDate struct{ d time.Time }

func (f fixedValueDate) BankValueDate(context.Context, *domain.TreasuryTransfer) (time.Time, bool, error) {
	return f.d, true, nil
}

func TestR3_TheJournalIsPostedOnTheBankValueDate(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s) // BNK-07 reported 2027-03-31 23:59:59 UTC
	tc := &periodRecorder{period: tr16bOpen}
	h := handler.New(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency()).
		WithDispatchPolicy(allowDispatch{}).WithBankValueDates(fixedValueDate{time.Date(2027, 4, 1, 9, 0, 0, 0, time.UTC)})
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	if code, e, _ := r3Execute(t, r); code != http.StatusOK {
		t.Fatalf("execute: %d %s", code, e)
	}
	if len(tc.resolved) != 1 || tc.resolved[0] != "ent-123 2027-04-01T00:00:00Z" {
		t.Fatalf("resolved %v, want the bank value date", tc.resolved)
	}
}

// A value-date source with no date for the transfer holds its journal too.
type noValueDate struct{}

func (noValueDate) BankValueDate(context.Context, *domain.TreasuryTransfer) (time.Time, bool, error) {
	return time.Time{}, false, nil
}

func TestR3_NoEvidencedValueDateHoldsTheJournal(t *testing.T) {
	s := newMockStore()
	tr16bSettled(s)
	tc := &periodRecorder{period: tr16bOpen}
	h := handler.New(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency()).
		WithDispatchPolicy(allowDispatch{}).WithBankValueDates(noValueDate{})
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	if code, e, _ := r3Execute(t, r); code != http.StatusConflict || e != "bank_value_date_required" || len(tc.postedWith) != 0 {
		t.Fatalf("execute: %d %s posted %v", code, e, tc.postedWith)
	}
}
