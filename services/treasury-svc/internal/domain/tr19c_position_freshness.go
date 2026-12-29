package domain

import "time"

// Per-account balance verdicts on GET /positions (TR-19c). BNK-08: the view
// "cannot hide stale/partial sources", and a dashboard shows "stale/partial
// accounts".
const (
	// PositionBalanceCurrent: the account's latest balance is within
	// BankBalanceStalenessThreshold.
	PositionBalanceCurrent = "CURRENT"
	// PositionBalanceStale: the latest balance is older than the threshold.
	// It is still shown, labelled, never presented as current.
	PositionBalanceStale = "STALE"
	// PositionBalanceMissing: an ACTIVE account has no balance at all. The
	// row has no amount (null, never 0) and no as-of time.
	PositionBalanceMissing = "MISSING"
	// PositionBalanceUncertain: the latest balance is dated after now. It
	// is never current (ZS-TR-CTO-001 T7, "never authorize on a future
	// observation"; a balance in the future is "pending validation, not
	// fresh/eligible"). It is still shown, labelled.
	PositionBalanceUncertain = "UNCERTAIN"
)

// BankBalanceStale is the one rule for whether a single bank balance is
// current at now, for every treasury view: the CTO directive's rule
// (ZS-TR-CTO-001 T1/T7, owner ratification pending), which
// BalanceEligibleForCommitment already enforces for transfers. A balance
// is current only while as_of <= now < as_of + BankBalanceStalenessThreshold:
// "equality at expiry blocks", and a balance dated after now (however
// close) is never current. Views and commitments therefore cannot
// disagree on whether a balance is current.
func BankBalanceStale(asOf, now time.Time) bool {
	return BalanceEligibleForCommitment(asOf, now) != nil
}

// PositionBalanceStatus is an account's verdict on the per-account list,
// and whether the account is listed at all. Only an ACTIVE account is
// expected to report a balance, so only an ACTIVE account without one is
// MISSING; a draft, pending, suspended or closed account without one is
// not listed (as before). Any account with a balance is listed with its
// age verdict.
func PositionBalanceStatus(accountStatus string, bal *CashBalance, now time.Time) (status string, listed bool) {
	if bal == nil {
		if accountStatus == BankAccountActive {
			return PositionBalanceMissing, true
		}
		return "", false
	}
	if bal.AsOfTimestamp.After(now) {
		return PositionBalanceUncertain, true
	}
	if BankBalanceStale(bal.AsOfTimestamp, now) {
		return PositionBalanceStale, true
	}
	return PositionBalanceCurrent, true
}
