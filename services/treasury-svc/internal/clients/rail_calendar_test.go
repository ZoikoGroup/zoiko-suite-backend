package clients_test

// Tracker TR-15b4b (B54): treasury asks banking-connector-svc's rail calendar as itself, and anything but a decision is
// "could not be checked".

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"zoiko.io/treasury-svc/internal/clients"
	"zoiko.io/treasury-svc/internal/domain"
)

func TestRailCalendar_AsksAsTheSystemAndDecodesTheDecision(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"eligible":false,"reason":"non_business_day","non_business":"HOLIDAY","holiday_name":"New Year","detail":"closed",
			"bank_identifier":"BANK 01&x","currency_code":"USD","execution_date":"2027-01-01","local_date":"2026-12-31","due_today":false,
			"value_date_guaranteed":true,"profile_id":"p-1","profile_digest":"v1:sha256:aa","rail_code":"FEDWIRE","timezone":"America/New_York"}`))
	}))
	defer srv.Close()
	c := clients.NewRailCalendarHTTPClient(srv.URL + "/")
	d, err := c.RailEligibility(context.Background(), "tenant-a", "corr-1", "BANK 01&x", "USD", "2027-01-01")
	if err != nil {
		t.Fatal(err)
	}
	want := domain.RailEligibility{Reason: "non_business_day", NonBusiness: "HOLIDAY", HolidayName: "New Year", Detail: "closed", BankIdentifier: "BANK 01&x",
		CurrencyCode: "USD", ExecutionDate: "2027-01-01", LocalDate: "2026-12-31", ValueDateGuaranteed: true, ProfileID: "p-1", ProfileDigest: "v1:sha256:aa"}
	if *d != want {
		t.Fatalf("decoded %+v", *d)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/v1/banking/rail-calendars/eligibility" {
		t.Fatalf("asked %s %s", got.Method, got.URL.Path)
	}
	q := got.URL.Query()
	if q.Get("bank_identifier") != "BANK 01&x" || q.Get("currency_code") != "USD" || q.Get("execution_date") != "2027-01-01" || len(q) != 3 {
		t.Fatalf("query %v", q)
	}
	for h, v := range map[string]string{"X-Tenant-Id": "tenant-a", "X-Source-Channel": "system", "X-Correlation-Id": "corr-1", "Accept": "application/json"} {
		if got.Header.Get(h) != v {
			t.Errorf("%s = %q, want %q", h, got.Header.Get(h), v)
		}
	}
	// treasury asks as itself: the approver or releaser is not the reader of Banking's calendar
	if got.Header.Get("X-Principal-Id") != "" {
		t.Errorf("a principal was sent: %q", got.Header.Get("X-Principal-Id"))
	}
}

func TestRailCalendar_NoCorrelationHeaderWhenNone(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = r.Header.Values("X-Correlation-Id")
		_, _ = w.Write([]byte(`{"eligible":true}`))
	}))
	defer srv.Close()
	if _, err := clients.NewRailCalendarHTTPClient(srv.URL).RailEligibility(context.Background(), "t", "", "B", "USD", "2027-01-04"); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 0 {
		t.Fatalf("sent %v", sent)
	}
}

func TestRailCalendar_AnythingButADecisionIsUnavailable(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"forbidden":   func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusForbidden) },
		"bad request": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusBadRequest) },
		"not found":   func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) },
		"not json":    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`<html>`)) },
		"empty body":  func(w http.ResponseWriter, _ *http.Request) {},
		"no content":  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
		// a body that decodes as a decision is still not one unless banking-connector-svc answered 200
		"a decision under 202": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"eligible":true,"profile_id":"p","profile_digest":"d"}`))
		},
		"a decision under 409": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"eligible":true,"profile_id":"p","profile_digest":"d"}`))
		},
		"oversized": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"detail":"` + strings.Repeat("x", 1<<20) + `"}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			d, err := clients.NewRailCalendarHTTPClient(srv.URL).RailEligibility(context.Background(), "t", "c", "B", "USD", "2027-01-04")
			if !errors.Is(err, domain.ErrRailCalendarUnavailable) || d != nil {
				t.Fatalf("%v %+v", err, d)
			}
		})
	}
}

func TestRailCalendar_A5xxIsRetriedThenUnavailable(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	_, err := clients.NewRailCalendarHTTPClient(srv.URL).RailEligibility(context.Background(), "t", "c", "B", "USD", "2027-01-04")
	if !errors.Is(err, domain.ErrRailCalendarUnavailable) || !strings.Contains(err.Error(), "503") || calls.Load() != 3 {
		t.Fatalf("%v after %d calls", err, calls.Load())
	}

	// a blip is retried and the decision used
	calls.Store(0)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "blip", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"eligible":true,"profile_id":"p"}`))
	}))
	defer srv2.Close()
	d, err := clients.NewRailCalendarHTTPClient(srv2.URL).RailEligibility(context.Background(), "t", "c", "B", "USD", "2027-01-04")
	if err != nil || !d.Eligible || d.ProfileID != "p" || calls.Load() != 2 {
		t.Fatalf("%v %+v after %d calls", err, d, calls.Load())
	}
}

func TestRailCalendar_UnreachableAndCancelledAreUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	if _, err := clients.NewRailCalendarHTTPClient(url).RailEligibility(context.Background(), "t", "c", "B", "USD", "2027-01-04"); !errors.Is(err, domain.ErrRailCalendarUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
	if _, err := clients.NewRailCalendarHTTPClient("://bad").RailEligibility(context.Background(), "t", "c", "B", "USD", "2027-01-04"); !errors.Is(err, domain.ErrRailCalendarUnavailable) {
		t.Fatalf("bad base URL: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"eligible":true}`)) }))
	defer live.Close()
	if _, err := clients.NewRailCalendarHTTPClient(live.URL).RailEligibility(ctx, "t", "c", "B", "USD", "2027-01-04"); !errors.Is(err, domain.ErrRailCalendarUnavailable) {
		t.Fatalf("cancelled: %v", err)
	}
}
