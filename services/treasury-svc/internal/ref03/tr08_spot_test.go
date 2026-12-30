package ref03

// Tracker TR-08 (directive T11): the rate a cash position translates at is REF-03's direct SPOT rate, exact, named by
// its observation; never inverted or triangulated.

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

func TestSpotRate_DirectPairExactAndNamed(t *testing.T) {
	srv, calls, _, _ := fake(t, map[string][2]string{"EUR/USD": {"1.0850123456789", "2026-09-14"}})
	got, err := reader(srv.URL).SpotRate(context.Background(), "tenant-1", "EUR", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if got.Rate != "1.0850123456789" || got.RateID != "ref03:obs-EURUSD" || got.Source != "REF-03" || got.RateType != "SPOT" ||
		got.Base != "EUR" || got.Quote != "USD" || !got.MarketDate.Equal(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v", got)
	}
	q := (*calls)[0]
	if len(*calls) != 1 || q.Get("base") != "EUR" || q.Get("quote") != "USD" || q.Get("rate_type") != "SPOT" ||
		q.Get("market_date") != "2026-09-15" || q.Get("max_age_days") != "31" {
		t.Fatalf("asked %v", *calls)
	}
}

// Only the opposite pair is published: no inversion without an approved rule, so the rate is missing, and the
// inverse is never even asked for.
func TestSpotRate_NeverInverts(t *testing.T) {
	srv, calls, _, _ := fake(t, map[string][2]string{"USD/JPY": {"150", "2026-09-15"}})
	_, err := reader(srv.URL).SpotRate(context.Background(), "t", "JPY", "USD")
	if !errors.Is(err, domain.ErrFXRateNotFound) {
		t.Fatalf("want missing, got %v", err)
	}
	if len(*calls) != 1 || (*calls)[0].Get("base") != "JPY" {
		t.Fatalf("asked %v", *calls)
	}
}

func TestSpotRate_InvalidMissingAndUnavailableAreDistinct(t *testing.T) {
	srv, _, _, status := fake(t, map[string][2]string{"EUR/USD": {"1/3", "2026-09-15"}})
	r := reader(srv.URL)
	_, err := r.SpotRate(context.Background(), "t", "EUR", "USD")
	if !errors.Is(err, domain.ErrTranslationRateInvalid) || errors.Is(err, domain.ErrFXRateNotFound) {
		t.Fatalf("a rate that is not a decimal is invalid: %v", err)
	}
	if _, err := r.SpotRate(context.Background(), "t", "AUD", "USD"); !errors.Is(err, domain.ErrFXRateNotFound) {
		t.Fatalf("missing: %v", err)
	}
	*status = 500
	_, err = r.SpotRate(context.Background(), "t", "EUR", "USD")
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, domain.ErrFXRateNotFound) || errors.Is(err, domain.ErrTranslationRateInvalid) {
		t.Fatalf("5xx is unavailable: %v", err)
	}
}
