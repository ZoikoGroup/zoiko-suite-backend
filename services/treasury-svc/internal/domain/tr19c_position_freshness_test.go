package domain

import (
	"testing"
	"time"
)

// TR-19c: one age rule for a single bank balance, shared by the per-account
// list and the composed cash position.
func TestTR19c_BankBalanceStale(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		asOf time.Time
		want bool
	}{
		{"now", now, false},
		{"exactly the threshold", now.Add(-BankBalanceStalenessThreshold), false},
		{"a nanosecond past", now.Add(-BankBalanceStalenessThreshold - time.Nanosecond), true},
		{"zero time", time.Time{}, true},
		// A future as-of (bank clock ahead) is not stale; the rule only
		// judges age.
		{"future", now.Add(time.Hour), false},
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
