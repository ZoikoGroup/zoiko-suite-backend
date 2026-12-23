package domain

import (
	"testing"
	"time"
)

// TR-19c: one age rule for a single bank balance, shared by the per-account
// list and the composed cash position. It is the CTO directive's rule
// (ZS-TR-CTO-001 T1/T7), the one BalanceEligibleForCommitment enforces for
// transfers: current only while as_of <= now < as_of + threshold.
func TestTR19c_BankBalanceStale(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		asOf time.Time
		want bool
	}{
		{"now", now, false},
		{"a nanosecond inside", now.Add(-BankBalanceStalenessThreshold + time.Nanosecond), false},
		// T1: "equality at expiry blocks".
		{"exactly the threshold", now.Add(-BankBalanceStalenessThreshold), true},
		{"a nanosecond past", now.Add(-BankBalanceStalenessThreshold - time.Nanosecond), true},
		{"zero time", time.Time{}, true},
		// T7: a future observation is never fresh, however close.
		{"a nanosecond in the future", now.Add(time.Nanosecond), true},
		{"an hour in the future", now.Add(time.Hour), true},
	} {
		if got := BankBalanceStale(c.asOf, now); got != c.want {
			t.Errorf("%s: BankBalanceStale = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestTR19c_PositionBalanceStatus(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	fresh := &CashBalance{AvailableBalance: "1", AsOfTimestamp: now}
	old := &CashBalance{AvailableBalance: "1", AsOfTimestamp: now.Add(-48 * time.Hour)}
	for _, c := range []struct {
		name   string
		status string
		bal    *CashBalance
		want   string
		listed bool
	}{
		{"active fresh", BankAccountActive, fresh, PositionBalanceCurrent, true},
		{"active stale", BankAccountActive, old, PositionBalanceStale, true},
		{"active future-dated", BankAccountActive, &CashBalance{AvailableBalance: "1", AsOfTimestamp: now.Add(time.Minute)}, PositionBalanceUncertain, true},
		{"suspended future-dated", BankAccountSuspended, &CashBalance{AvailableBalance: "1", AsOfTimestamp: now.Add(time.Minute)}, PositionBalanceUncertain, true},
		{"active missing", BankAccountActive, nil, PositionBalanceMissing, true},
		{"suspended stale", BankAccountSuspended, old, PositionBalanceStale, true},
		{"suspended missing", BankAccountSuspended, nil, "", false},
		{"draft missing", BankAccountDraft, nil, "", false},
		{"pending missing", BankAccountPendingVerification, nil, "", false},
		{"closed missing", BankAccountClosed, nil, "", false},
		{"closed fresh", BankAccountClosed, fresh, PositionBalanceCurrent, true},
	} {
		got, listed := PositionBalanceStatus(c.status, c.bal, now)
		if got != c.want || listed != c.listed {
			t.Errorf("%s: (%q, %v), want (%q, %v)", c.name, got, listed, c.want, c.listed)
		}
	}
}

// A composed cash position is current only if every balance in it is: a
// future-dated balance is not the oldest, so judging only the oldest would
// miss it.
func TestTR19c_CashPositionStaleJudgesEveryBalance(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	line := func(asOf time.Time) CashPositionAccountLine {
		return CashPositionAccountLine{BankAccountID: "a", Balance: "1", AsOfTimestamp: asOf}
	}
	for _, c := range []struct {
		name  string
		lines []CashPositionAccountLine
		want  bool
	}{
		{"all fresh", []CashPositionAccountLine{line(now.Add(-time.Hour)), line(now)}, false},
		{"one future among fresh", []CashPositionAccountLine{line(now.Add(-time.Hour)), line(now.Add(time.Minute))}, true},
		{"oldest exactly at the threshold", []CashPositionAccountLine{line(now.Add(-BankBalanceStalenessThreshold)), line(now)}, true},
		{"oldest past the threshold", []CashPositionAccountLine{line(now.Add(-48 * time.Hour)), line(now)}, true},
		{"no lines", nil, false},
	} {
		if got := CashPositionStale(false, c.lines, now); got != c.want {
			t.Errorf("%s: CashPositionStale = %v, want %v", c.name, got, c.want)
		}
	}
	if !CashPositionStale(true, nil, now) {
		t.Error("stale at calculation must stay stale")
	}
}
