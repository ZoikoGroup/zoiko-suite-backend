package domain

import (
	"fmt"
	"time"
)

// BalanceEligibleForCommitment decides whether a bank balance observed at
// asOf may stand as the account's cash at now, for a decision that commits
// cash (a BNK-09 transfer). TR-03 with the CTO's recommendation
// ZS-TR-CTO-001 (owner ratification pending):
//
//   - A balance observed after now is never eligible (T7: "never authorize
//     on a future observation"): ErrLiquidityUncertain. The caller must not
//     fall back to an older balance.
//   - A balance BankBalanceStalenessThreshold old or older is stale
//     (T1: "eligible only while as_of ≤ now < as_of + cap; equality at
//     expiry blocks"): ErrCashSourceStale.
//
// now must be the authoritative clock at the moment of the decision, not a
// timestamp taken earlier.
func BalanceEligibleForCommitment(asOf, now time.Time) error {
	if asOf.After(now) {
		return fmt.Errorf("%w: the latest balance is dated %s, after now", ErrLiquidityUncertain, asOf.UTC().Format(time.RFC3339Nano))
	}
	if now.Sub(asOf) >= BankBalanceStalenessThreshold {
		return fmt.Errorf("%w: the latest balance is as of %s, %s old or older",
			ErrCashSourceStale, asOf.UTC().Format(time.RFC3339), BankBalanceStalenessThreshold)
	}
	return nil
}
