package domain

// CTO directive ZS-FIN-CTO-003 P0 containment: "Disable early future-dated dispatch, unverified cut-off execution,
// stub-to-production paths, blind retry of unknown outcomes, untyped/unapproved routes and unsupported automated GL
// correction." And Q18: "TR-16b date — Reject. UTC BNK-07 status receipt date is not the accounting or bank value date.
// ... Hold PENDING_ACCOUNTING; do not fabricate date."

import "time"

var (
	// ErrValueDateNotReached (Q3): a forward-dated transfer is never sent before its value date.
	ErrValueDateNotReached = errorString("the transfer's value date has not been reached; it is not sent before then")
	// ErrTransferTypeRequired (Q1): no transfer is dispatched without a governed, enabled transfer type. None exists until
	// the type register (TR-15b) is built and its types enabled by their owners.
	ErrTransferTypeRequired = errorString("the transfer has no governed transfer type; untyped transfers are not dispatched")
	// ErrDispatchCutoffUnverified (Q4): no real dispatch until a certified bank and rail calendar confirms the cut-off and
	// value date.
	ErrDispatchCutoffUnverified = errorString("no certified bank and rail calendar confirms the cut-off and value date; nothing is dispatched")
	// ErrBankValueDateRequired (Q18, TR-16b): a cross-entity journal is held until the bank's value date of the
	// settlement is evidenced; the date BNK-07 reported the status is not used.
	ErrBankValueDateRequired = errorString("the bank's value date of the settlement is not evidenced; the journal is held, not posted")
)

// ValueDateNotReached reports whether valueDate (YYYY-MM-DD) is after now's UTC date. A transfer with no value date
// (created before TR-15) is for immediate execution.
func ValueDateNotReached(valueDate string, now time.Time) bool {
	if valueDate == "" {
		return false
	}
	d, err := time.Parse(time.DateOnly, valueDate)
	return err == nil && d.After(UTCDate(now))
}
