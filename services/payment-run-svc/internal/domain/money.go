package domain

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
)

// Exact money for the hand-off to Banking (tracker PY-07). The instruction's
// net amount lives in a NUMERIC(18,2) column; the amount sent to BNK-06 is
// that column's own text, never a float64 that was printed again. A float64
// carries at most 15 significant decimal digits, and the column holds 18, so
// an amount from 10,000,000,000,000.00 up would reach the bank changed.

// ErrAmountNotExact is an amount this service cannot carry to the bank
// without changing it: not a positive decimal of at most two places, or too
// large for the column (or, coming from a float64 upstream, too large to have
// arrived exactly).
var ErrAmountNotExact = sentinel("amount must be positive with at most two decimal places, and small enough to be carried exactly")

// maxFloatExactCents bounds amounts that reach this service as a float64
// (the AP-09 and AP-10 responses). Below 10^13 an amount with two decimal
// places has at most 15 significant digits, so the float64 a JSON decoder
// produced maps back to exactly one cent value. From 10^13 it may not.
const maxFloatExactCents = 1_000_000_000_000_000 // 10^13 units, in cents

var centsText = regexp.MustCompile(`^([0-9]{1,16})(?:\.([0-9]{1,2}))?$`)

// ParseCents reads non-negative decimal text with at most two places (the
// form `net_amount::text` returns) as an exact count of cents. Anything the
// NUMERIC(18,2) column would round or overflow is ErrAmountNotExact.
func ParseCents(s string) (int64, error) {
	m := centsText.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("%w: %q", ErrAmountNotExact, s)
	}
	units, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %q", ErrAmountNotExact, s)
	}
	frac := m[2]
	for len(frac) < 2 {
		frac += "0"
	}
	cents, _ := strconv.ParseInt(frac, 10, 64)
	return units*100 + cents, nil
}

// FormatCents writes cents as the decimal text the column stores ("12.30").
func FormatCents(c int64) string {
	sign := ""
	if c < 0 {
		sign, c = "-", -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}

// CentsFromFloat returns the exact cent value of an amount that reached this
// service as a float64, and false when there is none: the value had more than
// two decimal places (10.005), is not finite, or is too large for a float64
// to have carried exactly. It never rounds an amount to make it fit.
func CentsFromFloat(v float64) (int64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) >= maxFloatExactCents/100 {
		return 0, false
	}
	c := math.Round(v * 100)
	if c/100 != v {
		return 0, false
	}
	return int64(c), true
}
