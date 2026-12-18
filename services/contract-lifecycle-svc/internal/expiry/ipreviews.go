package expiry

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// IPReviewStore is what the IP review sweep needs.
type IPReviewStore interface {
	SweepIPReviews(ctx context.Context, now time.Time, limit int) (int, error)
}

// IPReviewSweeper flags IP territory gaps and encumbrances (and licences) that need a reviewer. It writes events
// only: it never changes an asset, territory or encumbrance, and it decides nothing.
type IPReviewSweeper struct {
	store    IPReviewStore
	log      *zap.Logger
	interval time.Duration
	now      func() time.Time
}

func NewIPReviews(store IPReviewStore, log *zap.Logger) *IPReviewSweeper {
	if log == nil {
		log = zap.NewNop()
	}
	return &IPReviewSweeper{store: store, log: log, interval: Interval, now: time.Now}
}

// Run sweeps until ctx is cancelled.
func (s *IPReviewSweeper) Run(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		s.SweepOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SweepOnce writes every due flag, a batch at a time, and returns how many it wrote. A failure stops this pass;
// the next one retries.
func (s *IPReviewSweeper) SweepOnce(ctx context.Context) int {
	total := 0
	for {
		n, err := s.store.SweepIPReviews(ctx, s.now(), batch)
		total += n
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("ip review sweep failed", zap.Int("written_before_failure", n), zap.Error(err))
			}
			return total
		}
		if n > 0 {
			s.log.Info("ip review flags written", zap.Int("count", n))
		}
		if n < batch {
			return total
		}
	}
}
