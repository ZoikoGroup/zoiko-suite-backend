package statementevidence_test

// TR-05c2: Banking's confirmed transaction carries the bank's value date (schema 1.1.0) when the bank gave one; the
// consumer passes it through unchanged, never invents one, and refuses a value it cannot read as a date.

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/statementevidence"
)

func TestHandle_ValueDate(t *testing.T) {
	for _, c := range []struct {
		name  string
		value any // nil: absent
		want  string
		seen  string // "<none>": the store saw no value date
	}{
		{"absent", nil, "settled", "<none>"},
		{"a date", "2026-12-09", "settled", "2026-12-09"},
		{"a leap day", "2028-02-29", "settled", "2028-02-29"},
		{"null", "null", "settled", "<none>"},
		{"blank", "", statementevidence.OutcomeMalformed, ""},
		{"a timestamp", "2026-12-09T00:00:00Z", statementevidence.OutcomeMalformed, ""},
		{"day first", "09/12/2026", statementevidence.OutcomeMalformed, ""},
		{"no such day", "2026-02-30", statementevidence.OutcomeMalformed, ""},
		{"unpadded", "2026-1-09", statementevidence.OutcomeMalformed, ""},
		{"spaces", " 2026-12-09", statementevidence.OutcomeMalformed, ""},
		{"a number", 20261209, statementevidence.OutcomeMalformed, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &fakeStore{outcome: domain.MatchSettled}
			d := data()
			switch {
			case c.value == "null":
				d["value_date"] = nil
			case c.value != nil:
				d["value_date"] = c.value
			}
			out, err := statementevidence.NewHandler(s, zap.NewNop()).Handle(context.Background(), canonical(t, d))
			if err != nil || out != c.want {
				t.Fatalf("outcome = %s %v, want %s", out, err, c.want)
			}
			if c.want == statementevidence.OutcomeMalformed {
				if len(s.seen) != 0 {
					t.Fatal("the store must not be called")
				}
				return
			}
			got := "<none>"
			if v := s.seen[0].ValueDate; v != nil {
				got = *v
			}
			if got != c.seen {
				t.Fatalf("value date = %s, want %s", got, c.seen)
			}
			if s.seen[0].BookingDate() != "2026-12-10" {
				t.Fatalf("booking date = %s: the value date never replaces it", s.seen[0].BookingDate())
			}
		})
	}
}
