package domain_test

import (
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-16b: the journal is dated on the settlement's UTC day, at the day boundary and from any zone; no settlement, no
// date.
func TestTR16b_TransferPostingDate(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	cases := []struct {
		settled time.Time
		want    string
	}{
		{time.Date(2027, 3, 31, 23, 59, 59, 999999999, time.UTC), "2027-03-31"},
		{time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC), "2027-04-01"},
		{time.Date(2027, 4, 1, 5, 29, 59, 0, ist), "2027-03-31"}, // 23:59:59 UTC on 31 March
		{time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC), "2028-02-29"},
	}
	for _, c := range cases {
		settled := c.settled
		d, ok := domain.TransferPostingDate(&domain.TreasuryTransfer{SettledAt: &settled})
		if !ok || d.Format("2006-01-02") != c.want || d.Location() != time.UTC || d.Hour()+d.Minute()+d.Second()+d.Nanosecond() != 0 {
			t.Errorf("settled %v: %v %v, want %s at midnight UTC", c.settled, d, ok, c.want)
		}
	}
	var zero time.Time
	for _, tr := range []*domain.TreasuryTransfer{nil, {}, {SettledAt: &zero}} {
		if _, ok := domain.TransferPostingDate(tr); ok {
			t.Errorf("no settlement gave a posting date: %+v", tr)
		}
	}
}
