package kernel

import (
	"math/big"
	"regexp"
	"strings"
)

// LedgerScale is the most decimal places a ledger amount may carry: the scale of the money columns (NUMERIC(38,12)
// since migration 000037, ZS-DATA-001 §18). It equals domain.AmountScale; the kernel does not import domain, so
// TestLedgerScaleMatchesDomain holds the two together. How many decimals an amount may actually have is its
// currency's rule (REF-02 minor units: USD 2, JPY 0, KWD 3), applied where the currency is known.
const LedgerScale = 12

// LedgerIntegerDigits is the most digits before the decimal point NUMERIC(38,12) leaves.
const LedgerIntegerDigits = 26

// ledgerAmountRE is a plain decimal: no exponent, no fraction ("1/3" is a valid big.Rat), no sign handled here.
var ledgerAmountRE = regexp.MustCompile(`^[0-9]{1,26}(\.[0-9]{1,12})?$`)

// parseLedgerAmount parses a plain decimal the ledger can hold exactly. It refuses exponents and fractions, which
// big.Rat would accept ("1e100000000" allocates without bound; "1/3" is no amount), more than LedgerScale decimals and
// more than LedgerIntegerDigits integer digits. signed admits a leading minus.
func parseLedgerAmount(s string, signed bool) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	neg := false
	if signed && strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	}
	if !ledgerAmountRE.MatchString(s) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, false
	}
	if neg {
		r.Neg(r)
	}
	return r, true
}

// decimalPlaces is the number of decimal places r needs (trailing zeros do not count), or -1 when it needs more
// than LedgerScale or does not terminate.
func decimalPlaces(r *big.Rat) int {
	x := new(big.Rat).Set(r)
	ten := big.NewRat(10, 1)
	for n := 0; n <= LedgerScale; n++ {
		if x.IsInt() {
			return n
		}
		x.Mul(x, ten)
	}
	return -1
}

// money renders an amount for a record, a message or a comparison. An amount of two decimals or fewer renders exactly
// as it always has ("100.00"), so stored totals, hashes and signatures over existing records do not move; an amount
// with more decimals renders them all, never rounded into agreement with another figure.
func money(r *big.Rat) string {
	n := decimalPlaces(r)
	switch {
	case n < 0:
		return r.FloatString(LedgerScale)
	case n < 2:
		return r.FloatString(2)
	default:
		return r.FloatString(n)
	}
}

// fitsUnits reports whether r has no more decimals than a currency of the given minor units allows.
func fitsUnits(r *big.Rat, units int) bool {
	n := decimalPlaces(r)
	return n >= 0 && n <= units
}
