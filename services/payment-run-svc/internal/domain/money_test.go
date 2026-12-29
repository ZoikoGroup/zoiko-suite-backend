package domain

import (
	"errors"
	"testing"
)

func TestParseCents(t *testing.T) {
	ok := map[string]int64{
		"0": 0, "1": 100, "1.5": 150, "1.50": 150, "10.01": 1001, "0.01": 1,
		"9999999999999999.99": 999999999999999999, // the column's largest value, which has no float64
	}
	for in, want := range ok {
		got, err := ParseCents(in)
		if err != nil || got != want {
			t.Errorf("ParseCents(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", " 1.00", "1.00 ", "-1.00", "+1", "10.005", "1e3", "1.", ".5", "1,00",
		"10000000000000000.00", "NaN", "0x10"} {
		if _, err := ParseCents(in); !errors.Is(err, ErrAmountNotExact) {
			t.Errorf("ParseCents(%q): want ErrAmountNotExact, got %v", in, err)
		}
	}
}

func TestFormatCents(t *testing.T) {
	for c, want := range map[int64]string{0: "0.00", 1: "0.01", 150: "1.50", 20000: "200.00", -5: "-0.05",
		999999999999999999: "9999999999999999.99"} {
		if got := FormatCents(c); got != want {
			t.Errorf("FormatCents(%d) = %q; want %q", c, got, want)
		}
		if c >= 0 {
			if back, err := ParseCents(FormatCents(c)); err != nil || back != c {
				t.Errorf("round trip of %d gave %d, %v", c, back, err)
			}
		}
	}
}

func TestCentsFromFloat(t *testing.T) {
	ok := map[float64]int64{0.01: 1, 10.01: 1001, 150.25: 15025, 200: 20000, 0.3: 30, 9999999999999.99: 999999999999999}
	for in, want := range ok {
		got, exact := CentsFromFloat(in)
		if !exact || got != want {
			t.Errorf("CentsFromFloat(%v) = %d, %v; want %d", in, got, exact, want)
		}
	}
	// Refused, never rounded: more than two places, a float sum that is not a cent value, and
	// amounts too large for a float64 to have carried exactly.
	tenth, fifth := 0.1, 0.2 // variables, so the sum is float64 arithmetic, not an exact constant
	for _, in := range []float64{10.005, 0.001, tenth + fifth, 10000000000000.00, 12345678901234.56} {
		if c, exact := CentsFromFloat(in); exact {
			t.Errorf("CentsFromFloat(%v) = %d; want refused", in, c)
		}
	}
}
