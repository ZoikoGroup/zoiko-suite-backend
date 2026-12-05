package currency_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zoiko.io/banking-connector-svc/internal/currency"
	"zoiko.io/banking-connector-svc/internal/domain"
)

var day = time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)

func registry(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32, *[]string) {
	t.Helper()
	var calls atomic.Int32
	var urls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		urls = append(urls, r.URL.String())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &urls
}

func TestRule_KnownCurrency_AsOfTheStatementDate_Cached(t *testing.T) {
	srv, calls, urls := registry(t, http.StatusOK, `{"code":"BHD","minor_unit":{"minor_unit":3}}`)
	c := currency.New(srv.URL)
	r, err := c.Rule(context.Background(), "BHD", day)
	if err != nil || r != (domain.CurrencyRule{Code: "BHD", MinorUnits: 3, Known: true}) {
		t.Fatalf("got %+v, %v", r, err)
	}
	if !strings.Contains((*urls)[0], "/v1/currencies/BHD?as_of=2026-08-15T00%3A00%3A00Z") {
		t.Fatalf("must ask for the units in force on the statement date: %s", (*urls)[0])
	}
	if _, err := c.Rule(context.Background(), "BHD", day); err != nil || calls.Load() != 1 {
		t.Fatalf("a repeat for the same currency and day is served from cache: %d calls, %v", calls.Load(), err)
	}
	// JPY: zero decimals is a real answer, not "missing".
	srv0, _, _ := registry(t, http.StatusOK, `{"code":"JPY","minor_unit":{"minor_unit":0}}`)
	if r, err := currency.New(srv0.URL).Rule(context.Background(), "JPY", day); err != nil || !r.Known || r.MinorUnits != 0 {
		t.Fatalf("JPY: %+v, %v", r, err)
	}
}

// Unknown to the registry, or no minor unit in force on that date: the data
// is the problem, so the rule says so (the statement will be quarantined).
func TestRule_UnknownCurrency_IsData(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"404":                      {http.StatusNotFound, `{"error":"NOT_FOUND"}`},
		"no minor unit in force":   {http.StatusOK, `{"code":"XXX"}`},
		"explicit null minor unit": {http.StatusOK, `{"code":"XXX","minor_unit":null}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, _ := registry(t, c.status, c.body)
			r, err := currency.New(srv.URL).Rule(context.Background(), "XXX", day)
			if err != nil || r.Known || r.Code != "XXX" {
				t.Fatalf("got %+v, %v; want Known=false, no error", r, err)
			}
		})
	}
}

// Anything that means the registry couldn't answer is unavailable: never a
// guess, and never a quarantine of a good statement.
func TestRule_RegistryProblems_AreUnavailable(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"500":                {http.StatusInternalServerError, ``},
		"503":                {http.StatusServiceUnavailable, ``},
		"400":                {http.StatusBadRequest, `{}`},
		"garbled":            {http.StatusOK, `{"minor_unit":`},
		"out-of-range units": {http.StatusOK, `{"minor_unit":{"minor_unit":9}}`},
		"negative units":     {http.StatusOK, `{"minor_unit":{"minor_unit":-1}}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, _ := registry(t, c.status, c.body)
			_, err := currency.New(srv.URL).Rule(context.Background(), "USD", day)
			if !errors.Is(err, domain.ErrCurrencyRegistryUnavailable) {
				t.Fatalf("err = %v, want ErrCurrencyRegistryUnavailable", err)
			}
		})
	}
	// Unreachable.
	srv, _, _ := registry(t, http.StatusOK, `{}`)
	url := srv.URL
	srv.Close()
	if _, err := currency.New(url).Rule(context.Background(), "USD", day); !errors.Is(err, domain.ErrCurrencyRegistryUnavailable) {
		t.Fatalf("unreachable: err = %v", err)
	}
	// A failure is not cached: the next call asks again.
	bad, calls, _ := registry(t, http.StatusServiceUnavailable, ``)
	c := currency.New(bad.URL)
	_, _ = c.Rule(context.Background(), "USD", day)
	_, _ = c.Rule(context.Background(), "USD", day)
	if calls.Load() != 2 {
		t.Fatalf("a failed lookup must not be cached: %d calls", calls.Load())
	}
}

// A malformed code is refused before any call: it can't be an ISO 4217 code.
func TestRule_MalformedCode_IsData(t *testing.T) {
	srv, calls, _ := registry(t, http.StatusOK, `{}`)
	for _, code := range []string{"usd", "US", "EURO", "", "U$D"} {
		r, err := currency.New(srv.URL).Rule(context.Background(), code, day)
		if err != nil || r.Known {
			t.Fatalf("%q: %+v, %v", code, r, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("a malformed code must not reach the registry")
	}
}
