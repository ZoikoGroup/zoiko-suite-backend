package expiry

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// IPDateStore is what the IP date sweep needs.
type IPDateStore interface {
	SweepIPDates(ctx context.Context, now time.Time, limit int) (int, error)
}

// IPDateSweeper announces IP renewals that have come due and IP registrations whose expiry date has passed. It writes
// events only and never changes an asset's status.
type IPDateSweeper struct {
	store    IPDateStore
	log      *zap.Logger
	interval time.Duration
	now      func() time.Time
}

func NewIPDates(store IPDateStore, log *zap.Logger) *IPDateSweeper {
	if log == nil {
		log = zap.NewNop()
	}
	return &IPDateSweeper{store: store, log: log, interval: Interval, now: time.Now}
}

// Run sweeps until ctx is cancelled.
func (s *IPDateSweeper) Run(ctx context.Context) {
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
func (s *IPDateSweeper) SweepOnce(ctx context.Context) int {
	total := 0
	for {
		n, err := s.store.SweepIPDates(ctx, s.now(), batch)
		total += n
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("ip date sweep failed", zap.Int("written_before_failure", n), zap.Error(err))
			}
			return total
		}
		if n > 0 {
			s.log.Info("ip date notices written", zap.Int("count", n))
		}
		if n < batch {
			return total
		}
	}
}
