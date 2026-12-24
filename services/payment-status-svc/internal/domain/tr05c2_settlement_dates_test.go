package domain_test

import (
	"errors"
	"testing"
	"time"

	"zoiko.io/payment-status-svc/internal/domain"
)

func TestParseBankDate(t *testing.T) {
	for _, ok := range []string{"2026-12-09", "1900-01-01", "2028-02-29", "9999-12-31"} {
		if got, err := domain.ParseBankDate(ok); err != nil || got != ok {
			t.Errorf("%q: got %q %v", ok, got, err)
		}
	}
	for _, bad := range []string{"", "1899-12-31", "0000-01-01", "2026-02-30", "2027-02-29", "2026-13-01", "2026-1-09",
		"26-12-09", "2026/12/09", "09-12-2026", "2026-12-09T00:00:00Z", " 2026-12-09", "2026-12-09 ", "+2026-12-09"} {
		if _, err := domain.ParseBankDate(bad); !errors.Is(err, domain.ErrInvalidBankDate) {
			t.Errorf("%q: want ErrInvalidBankDate, got %v", bad, err)
		}
	}
}

func TestStatementTransaction_BookingDate(t *testing.T) {
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), "2026-12-10"},
		{time.Date(2026, 12, 10, 23, 59, 59, 0, time.UTC), "2026-12-10"},
		// The day is the UTC day, whatever zone the time was parsed in.
		{time.Date(2026, 12, 11, 1, 0, 0, 0, time.FixedZone("UTC+2", 2*3600)), "2026-12-10"},
	} {
		if got := (domain.StatementTransaction{TransactionDate: c.at}).BookingDate(); got != c.want {
			t.Errorf("%v: got %s, want %s", c.at, got, c.want)
		}
	}
	if got := domain.StatementEvidenceReference("line-1"); got != "bank-statement-line:line-1" {
		t.Errorf("reference = %s", got)
	}
}
