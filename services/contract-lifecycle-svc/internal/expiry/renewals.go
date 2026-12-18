package expiry

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// RenewalNoticeStore is what the renewal notice sweep needs.
type RenewalNoticeStore interface {
	SweepRenewalNotices(ctx context.Context, now time.Time, limit int) (int, error)
}

// RenewalNoticeSweeper announces contracts whose renewal notice date has come: today is on or after end date minus
// renewal_notice_days. One contract.renewal_notice_due event per contract per end date. It writes events only and never
// changes a contract's status; moving a lapsed contract to EXPIRED stays with Sweeper, which leaves a contract that is
// under a live legal matter (dispute or hold) as it is.
type RenewalNoticeSweeper struct {
	store    RenewalNoticeStore
	log      *zap.Logger
	interval time.Duration
	now      func() time.Time
}

func NewRenewalNotices(store RenewalNoticeStore, log *zap.Logger) *RenewalNoticeSweeper {
	if log == nil {
		log = zap.NewNop()
	}
	return &RenewalNoticeSweeper{store: store, log: log, interval: Interval, now: time.Now}
}

// Run sweeps until ctx is cancelled.
func (s *RenewalNoticeSweeper) Run(ctx context.Context) {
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

// SweepOnce writes every due notice, a batch at a time, and returns how many it wrote. A failure stops this pass; the
// next one retries.
func (s *RenewalNoticeSweeper) SweepOnce(ctx context.Context) int {
	total := 0
	for {
		n, err := s.store.SweepRenewalNotices(ctx, s.now(), batch)
		total += n
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("contract renewal notice sweep failed", zap.Int("written_before_failure", n), zap.Error(err))
			}
			return total
		}
		if n > 0 {
			s.log.Info("contract renewal notices written", zap.Int("count", n))
		}
		if n < batch {
			return total
		}
	}
}
