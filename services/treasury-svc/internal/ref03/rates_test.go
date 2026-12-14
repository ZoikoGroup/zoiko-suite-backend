package ref03

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// fake serves GET /v1/fx/rates:latest from "BASE/QUOTE" -> {rate, market_date}.
func fake(t *testing.T, rates map[string][2]string) (*httptest.Server, *[]url.Values, *http.Header, *int) {
	var calls []url.Values
	var hdr http.Header
	status := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		calls, hdr = append(calls, q), r.Header.Clone()
		if status != 0 {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "DEPENDENCY_UNAVAILABLE"})
			return
		}
		v, ok := rates[q.Get("base")+"/"+q.Get("quote")]
		if r.URL.Path != "/v1/fx/rates:latest" || !ok {
			w.WriteHeader(404)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "FX_RATE_MISSING"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"rate": v[0], "market_date": v[1],
			"components": []map[string]string{{"observation_id": "obs-" + q.Get("base") + q.Get("quote")}}})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &hdr, &status
}

func reader(url string) *Rates {
	r := New(url, nil, 31)
	r.now = func() time.Time { return time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC) }
	return r
}

func TestLatest_DirectSpotWithinTheWindow(t *testing.T) {
	srv, calls, hdr, _ := fake(t, map[string][2]string{"EUR/USD": {"1.105", "2026-09-14"}})
	got, err := reader(srv.URL).Latest(context.Background(), "tenant-1", "EUR", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if got.Rate != "1.10500000" || got.RateID != "ref03:obs-EURUSD" || got.CurrencyPair != "EUR/USD" ||
		!got.EffectiveAt.Equal(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v", got)
	}
	q := (*calls)[0]
	if q.Get("rate_type") != "SPOT" || q.Get("market_date") != "2026-09-15" || q.Get("max_age_days") != "31" {
		t.Fatalf("asked %v", q)
	}
	if hdr.Get("X-Tenant-Id") != "tenant-1" || hdr.Get("X-Workload-Id") != "treasury-svc" || hdr.Get("X-Principal-Id") != "" {
		t.Fatalf("headers %v", *hdr)
	}
}

// The opposite pair is inverted, then rounded half away from zero to treasury's NUMERIC(20,8); the version still
// names the exact REF-03 observation, so the unrounded rate is recoverable.
func TestLatest_InverseRoundedToTreasuryPrecision(t *testing.T) {
	srv, _, _, _ := fake(t, map[string][2]string{"USD/JPY": {"150", "2026-09-15"}})
	got, err := reader(srv.URL).Latest(context.Background(), "t", "JPY", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if got.Rate != "0.00666667" || got.RateID != "ref03:obs-USDJPY:inverse" {
		t.Fatalf("%+v", got)
	}
	if _, err := domain.ValidateRate(got.Rate); err != nil {
		t.Fatalf("the rate must fit treasury's column: %v", err)
	}
	if len(got.RateID) > 64 {
		t.Fatalf("rate_version is VARCHAR(64): %d", len(got.RateID))
	}
}

func TestLatest_MissingAndUnavailableAreDistinct(t *testing.T) {
	srv, _, _, status := fake(t, map[string][2]string{"TRY/USD": {"0.000000001", "2026-09-15"}})
	r := reader(srv.URL)
	if _, err := r.Latest(context.Background(), "t", "AUD", "USD"); !errors.Is(err, domain.ErrFXRateNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := r.Latest(context.Background(), "t", "TRY", "USD"); !errors.Is(err, domain.ErrFXRateNotFound) {
		t.Fatalf("below precision is no usable rate, never 0: %v", err)
	}
	*status = 503
	_, err := r.Latest(context.Background(), "t", "EUR", "USD")
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, domain.ErrFXRateNotFound) {
		t.Fatalf("5xx must be unavailable, not missing: %v", err)
	}
	srv.Close()
	if _, err := r.Latest(context.Background(), "t", "EUR", "USD"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("down: %v", err)
	}
}
