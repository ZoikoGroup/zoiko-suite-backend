// Package expiry marks contracts EXPIRED once their end date has passed.
//
// Until now nothing moved a contract to EXPIRED: an EFFECTIVE contract past its
// end date stayed EFFECTIVE forever and only the commercial register's PAST_END
// state said otherwise. The sweep closes the ones that do not auto-renew. A
// contract that auto-renews is left alone and keeps showing PAST_END, because
// whether it really renewed is a decision a person has to record.
package expiry

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// Store is what the sweep needs.
type Store interface {
	ExpireDueContracts(ctx context.Context, now time.Time, limit int) (int, error)
}

// Interval is how often the sweep runs. End dates are calendar days, so a
// coarse interval is enough: a contract expires within an hour of its end date
// passing.
const Interval = time.Hour

// batch bounds one pass; a pass that fills it runs again at once.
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

// SweepOnce expires every due contract, a batch at a time, and returns how many
// it closed. A failure stops this pass; the next one retries.
func (s *Sweeper) SweepOnce(ctx context.Context) int {
	total := 0
	for {
		n, err := s.store.ExpireDueContracts(ctx, s.now(), batch)
		total += n
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("contract expiry sweep failed", zap.Int("expired_before_failure", n), zap.Error(err))
			}
			return total
		}
		if n > 0 {
			s.log.Info("contracts expired", zap.Int("count", n))
		}
		if n < batch {
			return total
		}
	}
}
