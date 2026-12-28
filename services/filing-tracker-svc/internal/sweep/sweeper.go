// Package sweep announces permit dates that have come due: renewal due and expired by date. It writes events only and
// never changes a permit's status.
package sweep

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/events"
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
	ctx = events.WithRunCorrelation(ctx, events.NewRunCorrelationID()) // one run, one system-originated id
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

// ReviewOverdueStore is what the containment review-overdue sweep needs (F6).
type ReviewOverdueStore interface {
	SweepOverdueReviews(ctx context.Context, now time.Time, limit int) (int, error)
}

// RunContainmentOverdue announces every ENGAGED containment switch (per-entity and tenant-wide) past its review deadline,
// once at start and then every interval, until ctx is cancelled. It only alerts: an overdue switch keeps blocking until an
// evidenced restore (D13). A failed pass is logged and retried on the next tick.
func RunContainmentOverdue(ctx context.Context, st ReviewOverdueStore, every time.Duration, log *zap.Logger) {
	if log == nil {
		log = zap.NewNop()
	}
	pass := func() {
		ctx := events.WithRunCorrelation(ctx, events.NewRunCorrelationID()) // one run, one system-originated id
		n, err := st.SweepOverdueReviews(ctx, time.Now(), 0)                // 0: page through every matching switch
		if err != nil {
			if ctx.Err() == nil {
				log.Error("containment review-overdue sweep failed", zap.Error(err))
			}
			return
		}
		if n > 0 {
			log.Warn("containment switches past their review deadline (still blocking)", zap.Int("count", n))
		}
	}
	pass()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}

// ReviewDueSoonStore is what the containment review-due-soon sweep needs (F6).
type ReviewDueSoonStore interface {
	SweepDueSoonReviews(ctx context.Context, now time.Time, window time.Duration, limit int) (int, error)
}

// RunContainmentDueSoon announces every ENGAGED containment switch (per-entity and tenant-wide) whose review deadline falls
// within window, once at start and then every interval, until ctx is cancelled. It only alerts: it never releases, restores or
// changes a switch. A failed pass is logged and retried on the next tick.
func RunContainmentDueSoon(ctx context.Context, st ReviewDueSoonStore, window, every time.Duration, log *zap.Logger) {
	if log == nil {
		log = zap.NewNop()
	}
	pass := func() {
		ctx := events.WithRunCorrelation(ctx, events.NewRunCorrelationID()) // one run, one system-originated id
		n, err := st.SweepDueSoonReviews(ctx, time.Now(), window, 0)        // 0: page through every matching switch
		if err != nil {
			if ctx.Err() == nil {
				log.Error("containment review-due-soon sweep failed", zap.Error(err))
			}
			return
		}
		if n > 0 {
			log.Warn("containment switches approaching their review deadline (still blocking)", zap.Int("count", n), zap.Duration("window", window))
		}
	}
	pass()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}
