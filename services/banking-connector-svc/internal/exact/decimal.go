// Package exact is this service's exact decimal type for money amounts and
// policy ratios (ZS-DATA-001 D06: "Authoritative money and rates use exact
// decimal types; binary floating point is prohibited").
//
// It is bank-reconciliation-svc's internal/exact (XC-04 copied it: each service
// is its own Go module, and the shared _contract MoneyDecimal is unsuitable, see
// XC-02), itself general-ledger-svc's domain.Amount made SIGNED: a statement
// line or balance is negative for money out / an overdrawn account.
//
// Why not _contract/types.MoneyDecimal: its Value() writes FloatString(12), so
// 100.50 would be stored as "100.500000000000" and the byte-identical read-back
// that migration 000016 guarantees would break; its MarshalJSON emits a JSON
// string, which would change this service's API and event payloads from a
// number to a string; and its parser accepts fractions such as "1/3".
package exact

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

// Scale is the most decimal places a Decimal may carry: the capacity of the
// money columns (ZS-DATA-001 §18 NUMERIC(38,12), held since migration 000016
// as NUMERIC bounded by a CHECK so values keep their own scale). More is
// refused, never rounded.
const Scale = 12

// IntegerDigits is the most digits before the decimal point: 38 - 12 = 26, the
// columns' CHECK bound (|v| < 1e26).
const IntegerDigits = 26

// maxText bounds the text parsed at all, and maxExponent a JSON number's
// exponent: big.Rat expands an exponent exactly, so "1e100000000" would
// otherwise allocate a hundred-million-digit number.
const (
	maxText     = 64
	maxExponent = 40
)

// ErrInvalid is a malformed, non-finite, over-scale or over-size decimal.
var ErrInvalid = errors.New("must be a finite decimal number with at most 12 decimal places and 26 integer digits")

// Decimal is an exact signed decimal. It holds canonical text (no exponent, no
// trailing zeros, no trailing point), so == compares values, and zero is
// always the empty string. Build one with Parse, never Decimal("...").
type Decimal string

// Parse reads an exact decimal: an optional sign, digits and an optional
// fraction. Exponents (as JSON numbers may carry) are expanded exactly.
// Fractions like "1/3", NaN and Inf are refused.
func Parse(s string) (Decimal, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	low := strings.ToLower(s)
	if len(s) > maxText || strings.ContainsAny(s, "/") || strings.Contains(low, "nan") || strings.Contains(low, "inf") {
		return "", fmt.Errorf("%w: %.20q", ErrInvalid, s)
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(strings.TrimPrefix(s[i+1:], "+"))
		if err != nil || exp > maxExponent || exp < -maxExponent {
			return "", fmt.Errorf("%w: %.20q", ErrInvalid, s)
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrInvalid, s)
	}
	return FromRat(r)
}

// Must is Parse for constants and tests; it panics on a bad literal.
func Must(s string) Decimal {
	d, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return d
}

// FromRat renders r canonically. It refuses more than Scale decimal places or
// IntegerDigits integer digits rather than rounding.
func FromRat(r *big.Rat) (Decimal, error) {
	if !r.IsInt() {
		scaled := new(big.Rat).Mul(r, new(big.Rat).SetInt(pow10(Scale)))
		if !scaled.IsInt() {
			return "", fmt.Errorf("%w: %s has more than %d decimal places", ErrInvalid, r.FloatString(Scale+6), Scale)
		}
	}
	if new(big.Rat).Abs(r).Cmp(new(big.Rat).SetInt(pow10(IntegerDigits))) >= 0 {
		return "", fmt.Errorf("%w: more than %d digits before the decimal point", ErrInvalid, IntegerDigits)
	}
	s := r.FloatString(Scale)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "" || s == "0" || s == "-0" {
		return "", nil
	}
	return Decimal(s), nil
}

// Rat is the exact value.
func (d Decimal) Rat() *big.Rat {
	r, ok := new(big.Rat).SetString(string(d))
	if !ok {
		return new(big.Rat)
	}
	return r
}

// String is the canonical decimal text ("0" for zero). It is what is written
// to NUMERIC columns and hashed into evidence.
func (d Decimal) String() string {
	if d == "" {
		return "0"
	}
	return string(d)
}

// Sign is -1, 0 or +1.
func (d Decimal) Sign() int { return d.Rat().Sign() }

// IsZero reports a zero value.
func (d Decimal) IsZero() bool { return d == "" }

// Cmp compares exactly: -1 if d < o, 0 if equal, +1 if d > o.
func (d Decimal) Cmp(o Decimal) int { return d.Rat().Cmp(o.Rat()) }

// Neg is -d.
func (d Decimal) Neg() Decimal {
	switch {
	case d == "":
		return ""
	case d[0] == '-':
		return d[1:]
	default:
		return "-" + d
	}
}

// Abs is |d|.
func (d Decimal) Abs() Decimal { return Decimal(strings.TrimPrefix(string(d), "-")) }

// Scale is the number of decimal places d actually has.
func (d Decimal) Scale() int {
	if i := strings.IndexByte(string(d), '.'); i >= 0 {
		return len(d) - i - 1
	}
	return 0
}

// Cents is d x 100 as an exact integer, for the legacy *_cents evidence
// columns. ok is false when d has more than two decimal places (a 3-decimal
// currency) or the result doesn't fit an int64: it is never rounded.
func (d Decimal) Cents() (cents int64, ok bool) {
	c := new(big.Rat).Mul(d.Rat(), big.NewRat(100, 1))
	if !c.IsInt() || !c.Num().IsInt64() {
		return 0, false
	}
	return c.Num().Int64(), true
}

// Sum adds exactly. The result is a *big.Rat: a sum can exceed the column
// bounds, and the caller decides whether that is an error.
func Sum(ds ...Decimal) *big.Rat {
	t := new(big.Rat)
	for _, d := range ds {
		t.Add(t, d.Rat())
	}
	return t
}

// MarshalJSON writes a JSON number, so the wire format of the API and event
// payloads is unchanged from the float64 it replaces.
func (d Decimal) MarshalJSON() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalJSON accepts a JSON number or a numeric string, exactly: a JSON
// number is never passed through float64. null is zero.
func (d *Decimal) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*d = ""
		return nil
	}
	var raw string
	if len(b) > 0 && b[0] == '"' {
		if err := json.Unmarshal(b, &raw); err != nil {
			return fmt.Errorf("%w: %s", ErrInvalid, b)
		}
	} else {
		var n json.Number
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(&n); err != nil {
			return fmt.Errorf("%w: %s", ErrInvalid, b)
		}
		raw = n.String()
	}
	v, err := Parse(raw)
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// Scan implements sql.Scanner, so a NUMERIC column lands as a canonical
// Decimal: "100.00" and "100" are the same value. NULL is zero.
func (d *Decimal) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*d = ""
		return nil
	case string:
		p, err := Parse(v)
		if err != nil {
			return err
		}
		*d = p
		return nil
	case []byte:
		return d.Scan(string(v))
	default:
		return fmt.Errorf("%w: cannot scan %T into a Decimal", ErrInvalid, src)
	}
}

// Value implements driver.Valuer: the canonical text, which Postgres reads
// into NUMERIC exactly.
func (d Decimal) Value() (driver.Value, error) { return d.String(), nil }

func pow10(n int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }
