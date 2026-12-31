package expiry

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeReviewStore struct {
	results []int
	err     error
	calls   int
	gotNow  time.Time
}

func (f *fakeReviewStore) SweepIPReviews(_ context.Context, now time.Time, _ int) (int, error) {
	f.gotNow = now
	if f.calls >= len(f.results) {
		return 0, f.err
	}
	n := f.results[f.calls]
	f.calls++
	return n, nil
}

func TestIPReviewSweepOnce_RunsAgainWhileBatchesFill(t *testing.T) {
	f := &fakeReviewStore{results: []int{batch, 3}}
	s := NewIPReviews(f, nil)
	if got := s.SweepOnce(context.Background()); got != batch+3 || f.calls != 2 {
		t.Fatalf("wrote %d in %d calls", got, f.calls)
	}
}

func TestIPReviewSweepOnce_FailureStopsThePass(t *testing.T) {
	f := &fakeReviewStore{results: []int{batch}, err: errors.New("db down")}
	s := NewIPReviews(f, nil)
	if got := s.SweepOnce(context.Background()); got != batch {
		t.Fatalf("wrote %d", got)
	}
}
