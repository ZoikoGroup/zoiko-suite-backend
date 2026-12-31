package expiry

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeNotices struct {
	results []int
	err     error
	calls   int
	gotNow  time.Time
}

func (f *fakeNotices) SweepRenewalNotices(_ context.Context, now time.Time, _ int) (int, error) {
	f.gotNow = now
	if f.calls >= len(f.results) {
		return 0, f.err
	}
	n := f.results[f.calls]
	f.calls++
	return n, nil
}

func TestRenewalNotices_RunsAgainWhileBatchesFill(t *testing.T) {
	f := &fakeNotices{results: []int{batch, 3}}
	if got := NewRenewalNotices(f, nil).SweepOnce(context.Background()); got != batch+3 || f.calls != 2 {
		t.Fatalf("total=%d calls=%d", got, f.calls)
	}
}

func TestRenewalNotices_StopsOnErrorAndUsesClock(t *testing.T) {
	f := &fakeNotices{results: []int{batch}, err: errors.New("db down")}
	s := NewRenewalNotices(f, nil)
	fixed := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }
	if got := s.SweepOnce(context.Background()); got != batch {
		t.Fatalf("total=%d", got)
	}
	if !f.gotNow.Equal(fixed) {
		t.Fatalf("clock not used: %v", f.gotNow)
	}
}
