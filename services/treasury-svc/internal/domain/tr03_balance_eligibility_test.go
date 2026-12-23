package domain_test

import (
	"errors"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// ZS-TR-CTO-001 T1/T7: eligible only while as_of ≤ now < as_of + cap.
// Equality at expiry blocks; a future observation is never eligible.
func TestTR03_BalanceEligibilityBoundaries(t *testing.T) {
	asOf := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	limit := domain.BankBalanceStalenessThreshold
	for _, tc := range []struct {
		name string
		now  time.Time
		want error
	}{
		{"observed this instant", asOf, nil},
		{"one nanosecond before expiry", asOf.Add(limit - time.Nanosecond), nil},
		{"exactly at expiry", asOf.Add(limit), domain.ErrCashSourceStale},
		{"after expiry", asOf.Add(limit + time.Minute), domain.ErrCashSourceStale},
		{"one nanosecond in the future", asOf.Add(-time.Nanosecond), domain.ErrLiquidityUncertain},
		{"an hour in the future", asOf.Add(-time.Hour), domain.ErrLiquidityUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := domain.BalanceEligibleForCommitment(asOf, tc.now)
			if tc.want == nil && err != nil {
				t.Fatalf("eligible balance refused: %v", err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// The same instant in another time zone is the same observation.
func TestTR03_BalanceEligibilityIgnoresTheTimeZoneOfTheValues(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	asOf := time.Date(2026, 12, 14, 23, 30, 0, 0, ist) // 18:00 UTC
	now := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
	if err := domain.BalanceEligibleForCommitment(asOf, now); !errors.Is(err, domain.ErrCashSourceStale) {
		t.Fatalf("24h later in another zone: err = %v, want stale", err)
	}
}
