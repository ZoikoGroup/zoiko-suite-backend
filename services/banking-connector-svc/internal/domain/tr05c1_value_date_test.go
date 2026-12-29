package domain

import (
	"errors"
	"testing"
)

func TestNormalizeBankDate(t *testing.T) {
	for _, ok := range []string{"2026-11-30", "2024-02-29", "1900-01-01", "9999-12-31"} {
		if got, err := NormalizeBankDate(ok); err != nil || got != ok {
			t.Fatalf("%q: got %q %v", ok, got, err)
		}
	}
	for _, bad := range []string{"", "2026-02-29", "2026-02-30", "2026-13-01", "2026-1-3", "26-11-30", "30/11/2026", "2026/11/30",
		"2026-11-30T00:00:00Z", "2026-11-30 ", " 2026-11-30", "1899-12-31", "0000-01-01", "Nov 30 2026", "20261130"} {
		if _, err := NormalizeBankDate(bad); !errors.Is(err, ErrInvalidValueDate) {
			t.Fatalf("%q: got %v, want ErrInvalidValueDate", bad, err)
		}
	}
}

func TestValidateLineValueDates(t *testing.T) {
	d, bad := "2026-11-30", "2026-11-31"
	if err := ValidateLineValueDates([]StatementLineIn{{}, {ValueDate: &d}, {}}); err != nil {
		t.Fatalf("absent and valid value dates: %v", err)
	}
	err := ValidateLineValueDates([]StatementLineIn{{ValueDate: &d}, {}, {ValueDate: &bad}})
	if !errors.Is(err, ErrInvalidValueDate) || err.Error() != "lines[2]: "+ErrInvalidValueDate.Error() {
		t.Fatalf("got %v, want the third line named", err)
	}
}
