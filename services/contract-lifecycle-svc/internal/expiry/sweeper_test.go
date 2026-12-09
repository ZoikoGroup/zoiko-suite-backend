package expiry

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeStore struct {
	results []int
	err     error
	calls   int
	gotNow  time.Time
}

func (f *fakeStore) ExpireDueContracts(_ context.Context, now time.Time, limit int) (int, error) {
	f.gotNow = now
	if f.calls >= len(f.results) {
		return 0, f.err
	}
	n := f.results[f.calls]
	f.calls++
	return n, nil
}

func TestSweepOnce_RunsAgainWhileBatchesFill(t *testing.T) {
	f := &fakeStore{results: []int{batch, batch, 7}}
	s := New(f, nil)
	if got := s.SweepOnce(context.Background()); got != 2*batch+7 {
		t.Fatalf("total = %d, want %d", got, 2*batch+7)
	}
	if f.calls != 3 {
		t.Fatalf("calls = %d, want 3", f.calls)
	}
}

func TestSweepOnce_StopsOnErrorAndKeepsCount(t *testing.T) {
	f := &fakeStore{results: []int{batch}, err: errors.New("db down")}
	s := New(f, nil)
	if got := s.SweepOnce(context.Background()); got != batch {
		t.Fatalf("total = %d, want %d", got, batch)
	}
}

func TestSweepOnce_UsesInjectedClock(t *testing.T) {
	f := &fakeStore{results: []int{0}}
	s := New(f, nil)
	fixed := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }
	s.SweepOnce(context.Background())
	if !f.gotNow.Equal(fixed) {
		t.Fatalf("store got %v, want %v", f.gotNow, fixed)
	}
}
