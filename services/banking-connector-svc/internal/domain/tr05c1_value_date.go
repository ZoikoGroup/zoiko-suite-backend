package domain

import (
	"errors"
	"fmt"
	"time"
)

// TR-05c1 (CTO directive ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18): a statement line carries the bank's value date
// beside its booking date (posted_date). BNK-04 lists "booking/value dates" on both the raw transaction and the
// canonical one. The value date is the bank's own; it is never derived. A line the bank gave none for has none
// ("unknown"), and the booking date is never copied into it: Q18 "do not fabricate date".

// ErrInvalidValueDate is a value date that is not a calendar date written YYYY-MM-DD.
var ErrInvalidValueDate = errors.New("value_date must be a calendar date written YYYY-MM-DD")

// bankDateLayout is the only accepted form: a calendar date with no time and no zone. A value date is a banking
// day at the account's bank, not an instant, so a timestamp would invite a zone conversion that moves it.
const bankDateLayout = "2006-01-02"

// NormalizeBankDate checks s is a calendar date written YYYY-MM-DD and returns it unchanged. Anything else (a
// timestamp, another order, a 31 February, surrounding spaces, one-digit months or days) is ErrInvalidValueDate:
// Postgres would accept and reinterpret several of those forms, so the check is made here, before the database sees
// the text. time.Parse with this layout is strict on every one of them (two-digit month and day, four-digit year, no
// trailing text), which the tests pin.
func NormalizeBankDate(s string) (string, error) {
	d, err := time.Parse(bankDateLayout, s)
	if err != nil || d.Year() < 1900 {
		return "", ErrInvalidValueDate
	}
	return s, nil
}

// ValidateLineValueDates checks every line's value date that is present. A missing one is allowed: the bank gave
// none. The error names the first offending line (0-based, as in the request).
func ValidateLineValueDates(lines []StatementLineIn) error {
	for i, l := range lines {
		if l.ValueDate == nil {
			continue
		}
		if _, err := NormalizeBankDate(*l.ValueDate); err != nil {
			return fmt.Errorf("lines[%d]: %w", i, err)
		}
	}
	return nil
}
