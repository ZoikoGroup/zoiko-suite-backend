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
)

// BankBalanceStale is the one age rule for a single bank balance: older
// than BankBalanceStalenessThreshold at now. A balance exactly at the
// threshold is still current. An as-of time in the future (a bank clock
// ahead of ours) is not stale; this rule judges age only.
func BankBalanceStale(asOf, now time.Time) bool {
	return now.Sub(asOf) > BankBalanceStalenessThreshold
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
	if BankBalanceStale(bal.AsOfTimestamp, now) {
		return PositionBalanceStale, true
	}
	return PositionBalanceCurrent, true
}
