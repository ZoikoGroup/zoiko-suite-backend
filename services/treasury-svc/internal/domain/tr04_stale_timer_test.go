package domain_test

import (
	"errors"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// The timer is due exactly when the rule every command applies first calls the oldest balance stale: one nanosecond
// before, the balance is still eligible; at due it is not (equality at expiry blocks).
func TestTR04_StaleTimerScheduleMatchesTheCommandRule(t *testing.T) {
	base := time.Date(2026, 12, 19, 9, 30, 0, 0, time.FixedZone("IST", 19800))
	lines := []domain.CashPositionAccountLine{
		{BankAccountID: "acct-new", AsOfTimestamp: base.Add(2 * time.Hour)},
		{BankAccountID: "acct-old", AsOfTimestamp: base},
		{BankAccountID: "acct-tie", AsOfTimestamp: base},
	}
	account, asOf, due, ok := domain.StaleTimerSchedule(lines)
	if !ok || account != "acct-old" || !asOf.Equal(base) || asOf.Location() != time.UTC || !due.Equal(base.Add(domain.BankBalanceStalenessThreshold)) {
		t.Fatalf("schedule: %s %s %s %v", account, asOf, due, ok)
	}
	if err := domain.BalanceEligibleForCommitment(asOf, due.Add(-time.Nanosecond)); err != nil {
		t.Fatalf("one nanosecond before due the balance must still be eligible: %v", err)
	}
	if err := domain.BalanceEligibleForCommitment(asOf, due); !errors.Is(err, domain.ErrCashSourceStale) {
		t.Fatalf("at due the balance must be stale: %v", err)
	}
	if !domain.CashPositionStale(false, lines, due) || domain.CashPositionStale(false, lines, due.Add(-time.Nanosecond)) {
		t.Fatal("the position must turn stale exactly at due")
	}
}

// A position that composed no balance has nothing that ages.
func TestTR04_NoBalanceNoTimer(t *testing.T) {
	if _, _, _, ok := domain.StaleTimerSchedule(nil); ok {
		t.Fatal("a timer for a position with no balance")
	}
}
