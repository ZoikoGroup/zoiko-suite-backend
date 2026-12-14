package domain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// AmountScale is the most decimal places a journal amount may carry: the capacity of the money columns
// (journal_lines, ledger_entries and the rest; ZS-DATA-001 §18's NUMERIC(38,12), held since migration 000037 as
// NUMERIC bounded by a CHECK so values keep their own scale). An amount with more is refused, never rounded. How many
// decimals a given amount may have is its currency's rule (REF-02 minor units), checked where the currency is known.
const AmountScale = 12

// AmountIntegerDigits is the most digits an amount may have before the decimal point: 38 - 12 = 26, the columns'
// CHECK bound (abs < 1e26). A larger amount would fail that CHECK; it is refused as invalid input instead.
const AmountIntegerDigits = 26

// maxAmountText bounds the text parsed at all, and maxAmountExponent the exponent of a JSON number: big.Rat expands an
// exponent exactly, so "1e100000000" would otherwise allocate a hundred-million-digit number.
const (
	maxAmountText     = 64
	maxAmountExponent = 40
)

// Amount is an exact decimal money amount (ZS-DATA-001 D06: "binary floating point is prohibited" for authoritative
// money). It holds the canonical decimal text, so == compares values; zero is always the empty string. JSON input may
// be a number or a string and is parsed exactly (a JSON number is never passed through float64); output is a JSON
// number, so the wire format of the journal API is unchanged. Build one with ParseAmount, never Amount("...").
type Amount string

// ErrAmountInvalid is a malformed, negative, non-finite or over-scale amount.
var ErrAmountInvalid = errorString("amount must be a non-negative decimal number")

// ParseAmount reads an exact decimal: digits with an optional fraction (exponents are accepted from JSON numbers and
// expanded exactly). Negative amounts are refused: a line is a debit or a credit.
func ParseAmount(s string) (Amount, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if len(s) > maxAmountText || strings.ContainsAny(s, "/") || strings.EqualFold(s, "nan") || strings.Contains(strings.ToLower(s), "inf") {
		return "", fmt.Errorf("%w: %.20q", ErrAmountInvalid, s)
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(strings.TrimPrefix(s[i+1:], "+"))
		if err != nil || exp > maxAmountExponent || exp < -maxAmountExponent {
			return "", fmt.Errorf("%w: %.20q", ErrAmountInvalid, s)
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() < 0 {
		return "", fmt.Errorf("%w: %q", ErrAmountInvalid, s)
	}
	return amountOf(r)
}

// MustAmount is ParseAmount for constants and tests; it panics on a bad literal.
func MustAmount(s string) Amount {
	a, err := ParseAmount(s)
	if err != nil {
		panic(err)
	}
	return a
}

// amountOf renders r canonically: no exponent, no trailing zeros, no trailing point. It refuses more than AmountScale
// decimals.
func amountOf(r *big.Rat) (Amount, error) {
	if !r.IsInt() {
		scaled := new(big.Rat).Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(AmountScale), nil)))
		if !scaled.IsInt() {
			return "", fmt.Errorf("%w: %s has more than %d decimal places", ErrAmountInvalid, r.FloatString(AmountScale+6), AmountScale)
		}
	}
	limit := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(AmountIntegerDigits), nil))
	if r.Cmp(limit) >= 0 {
		return "", fmt.Errorf("%w: more than %d digits before the decimal point", ErrAmountInvalid, AmountIntegerDigits)
	}
	s := r.FloatString(AmountScale)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "" || s == "0" || s == "-0" {
		return "", nil // the one zero: == compares values, and omitempty omits it as it did a float64 zero
	}
	return Amount(s), nil
}

// Rat is the exact value.
func (a Amount) Rat() *big.Rat {
	r, ok := new(big.Rat).SetString(string(a))
	if !ok {
		return new(big.Rat)
	}
	return r
}

// String is the canonical decimal text ("0" for zero), the form written to NUMERIC columns.
func (a Amount) String() string {
	if a == "" {
		return "0"
	}
	return string(a)
}

// Sign is -1, 0 or +1 (amounts are never negative, so effectively 0 or +1).
func (a Amount) Sign() int { return a.Rat().Sign() }

// IsZero reports a zero amount.
func (a Amount) IsZero() bool { return a.Sign() == 0 }

// Fixed renders the amount with at least min decimal places (more when it has them). Used where text must stay
// byte-identical for existing 2-decimal data, such as the approval fingerprint.
func (a Amount) Fixed(min int) string {
	r := a.Rat()
	scale := min
	for scale < AmountScale && !new(big.Rat).Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil))).IsInt() {
		scale++
	}
	return r.FloatString(scale)
}

// SumAmounts adds exactly.
func SumAmounts(as ...Amount) *big.Rat {
	t := new(big.Rat)
	for _, a := range as {
		t.Add(t, a.Rat())
	}
	return t
}

// MarshalJSON writes a JSON number.
func (a Amount) MarshalJSON() ([]byte, error) { return []byte(a.String()), nil }

// UnmarshalJSON accepts a JSON number or a numeric string, exactly. null leaves zero.
func (a *Amount) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*a = ""
		return nil
	}
	var raw string
	if len(b) > 0 && b[0] == '"' {
		if err := json.Unmarshal(b, &raw); err != nil {
			return fmt.Errorf("%w: %s", ErrAmountInvalid, b)
		}
	} else {
		var n json.Number
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(&n); err != nil {
			return fmt.Errorf("%w: %s", ErrAmountInvalid, b)
		}
		raw = n.String()
	}
	v, err := ParseAmount(raw)
	if err != nil {
		return err
	}
	*a = v
	return nil
}

// Scan implements sql.Scanner, so a NUMERIC column (read as ::text or decoded by the driver) lands as a canonical
// Amount: "100.00" and "100" are the same Amount, and "0.00" is zero. pgx calls it for this named string type ahead of
// unwrapping it to string. NULL is zero.
func (a *Amount) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*a = ""
		return nil
	case string:
		p, err := ParseAmount(v)
		if err != nil {
			return err
		}
		*a = p
		return nil
	case []byte:
		return a.Scan(string(v))
	default:
		return fmt.Errorf("%w: cannot scan %T into an Amount", ErrAmountInvalid, src)
	}
}

// Scale is the number of decimal places the amount actually has (0 for a whole amount or zero).
func (a Amount) Scale() int {
	if i := strings.IndexByte(string(a), '.'); i >= 0 {
		return len(a) - i - 1
	}
	return 0
}
