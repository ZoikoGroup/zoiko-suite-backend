// Package sweep announces permit dates that have come due: renewal due and expired by date. It writes events only and
// never changes a permit's status.
package sweep

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// Store is what the sweep needs.
type Store interface {
	SweepPermitDates(ctx context.Context, now time.Time, limit int) (int, error)
}

// Interval is how often the sweep runs. Dates are calendar days, so a coarse interval is enough.
const Interval = time.Hour

const batch = 200

type Sweeper struct {
	store    Store
	log      *zap.Logger
	interval time.Duration
	now      func() time.Time
}

func New(store Store, log *zap.Logger) *Sweeper {
	if log == nil {
		log = zap.NewNop()
	}
	return &Sweeper{store: store, log: log, interval: Interval, now: time.Now}
}

// Run sweeps until ctx is cancelled.
func (s *Sweeper) Run(ctx context.Context) {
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

// SweepOnce writes every due notice, a batch at a time, and returns how many it wrote. A failure stops this pass;
// the next one retries.
func (s *Sweeper) SweepOnce(ctx context.Context) int {
	total := 0
	for {
		n, err := s.store.SweepPermitDates(ctx, s.now(), batch)
		total += n
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("permit date sweep failed", zap.Int("written_before_failure", n), zap.Error(err))
			}
			return total
		}
		if n > 0 {
			s.log.Info("permit date notices written", zap.Int("count", n))
		}
		if n < batch {
			return total
		}
	}
}
