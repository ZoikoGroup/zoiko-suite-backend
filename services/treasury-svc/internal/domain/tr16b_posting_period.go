package domain

import "time"

// Tracker TR-16b (SPEC_DEVIATIONS A28, B40): a cross-entity transfer's journal is posted into the accounting period
// accounting-period-svc (REF-05) assigns to its settlement date, never into a calendar month treasury derives.

// PostingPeriod is REF-05's answer for one legal entity and date: the period's key (general-ledger-svc's
// fiscal_period), its state and whether it accepts a posting now. Date is the posting date asked about, YYYY-MM-DD.
type PostingPeriod struct {
	Key            string
	Date           string
	State          string
	PostingAllowed bool
	Reason         string
}

var (
	// ErrAccountingPeriodNotOpen: no period covers the posting date, several disagree, or the period does not accept
	// postings (soft or hard closed, under review). Definitive until the Controller reopens it: 409.
	ErrAccountingPeriodNotOpen = errorString("the accounting period for the transfer's settlement date does not accept the journal")
	// ErrAccountingPeriodUnavailable: accounting-period-svc did not answer, or answered something unreadable. The
	// journal is not posted (fail closed): 503, retry.
	ErrAccountingPeriodUnavailable = errorString("accounting-period-svc could not confirm the period of the transfer's settlement date")
)

// TransferPostingDate is the date a settled transfer's journal is posted on: its settlement's UTC date (T8: cash is
// recognised on settlement, not submission). Interim: BNK-07's event carries no bank booking or value date yet
// (TR-05c). ok is false for a transfer with no settlement on file.
func TransferPostingDate(t *TreasuryTransfer) (time.Time, bool) {
	if t == nil || t.SettledAt == nil || t.SettledAt.IsZero() {
		return time.Time{}, false
	}
	s := t.SettledAt.UTC()
	return time.Date(s.Year(), s.Month(), s.Day(), 0, 0, 0, 0, time.UTC), true
}
