// Package stalewatch fires the became-stale timers of published cash positions (tracker TR-04, SPEC_DEVIATIONS B39).
//
// A published position is judged stale on every read and every command from the age of its bank balances; nothing
// here changes that. What was missing is the notice: a position that aged into STALE emitted no
// cash-position.became-stale, because nothing ran when it crossed the threshold. Publishing schedules a durable timer
// (migration 000029); this sweep fires the due ones, each in a tenant-scoped transaction that marks the timer FIRED
// and enqueues the event to the outbox (the relay delivers it). Timers notify; they never authorize.
package stalewatch

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

// Store is what the sweep needs.
type Store interface {
	SweepCashPositionStaleTimers(ctx context.Context, limit int) (domain.StaleSweepResult, error)
}

// Interval is how often the sweep runs: the bound on how late, after a position goes stale, the notice is enqueued.
const Interval = 30 * time.Second

// batch bounds one pass; a pass that fills it runs again at once.
const batch = 200

// Metrics counts what the sweep did. Nil fields are not counted.
type Metrics struct {
	Fired, Cancelled, Rearmed, Failures prometheus.Counter
}

// NewMetrics registers the sweep's counters with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	labels := prometheus.Labels{"service": "treasury-svc"}
	m := &Metrics{
		Fired: prometheus.NewCounter(prometheus.CounterOpts{Name: "cash_position_stale_timers_fired_total",
			Help: "Published cash positions announced stale by their timer.", ConstLabels: labels}),
		Cancelled: prometheus.NewCounter(prometheus.CounterOpts{Name: "cash_position_stale_timers_cancelled_total",
			Help: "Due stale timers cancelled because their position was no longer published.", ConstLabels: labels}),
		Rearmed: prometheus.NewCounter(prometheus.CounterOpts{Name: "cash_position_stale_timers_rearmed_total",
			Help: "Stale timers recomputed under a new staleness policy version.", ConstLabels: labels}),
		Failures: prometheus.NewCounter(prometheus.CounterOpts{Name: "cash_position_stale_sweep_failures_total",
			Help: "Stale timer sweep passes that stopped on an error.", ConstLabels: labels}),
	}
	reg.MustRegister(m.Fired, m.Cancelled, m.Rearmed, m.Failures)
	return m
}

type Sweeper struct {
	store    Store
	metrics  *Metrics
	log      *zap.Logger
	interval time.Duration
}

func New(store Store, metrics *Metrics, log *zap.Logger) *Sweeper {
	if metrics == nil {
		metrics = &Metrics{}
	}
	return &Sweeper{store: store, metrics: metrics, log: log, interval: Interval}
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

func add(c prometheus.Counter, n int) {
	if c != nil && n > 0 {
		c.Add(float64(n))
	}
}

// SweepOnce fires every due timer, a batch at a time, and returns the totals.
func (s *Sweeper) SweepOnce(ctx context.Context) domain.StaleSweepResult {
	var total domain.StaleSweepResult
	for {
		res, err := s.store.SweepCashPositionStaleTimers(ctx, batch)
		total.Fired += res.Fired
		total.Cancelled += res.Cancelled
		total.Rearmed += res.Rearmed
		add(s.metrics.Fired, res.Fired)
		add(s.metrics.Cancelled, res.Cancelled)
		add(s.metrics.Rearmed, res.Rearmed)
		if err != nil {
			if ctx.Err() == nil {
				add(s.metrics.Failures, 1)
				s.log.Error("cash position stale timer sweep failed", zap.Int("fired_before_failure", res.Fired), zap.Error(err))
			}
			return total
		}
		if res.Fired+res.Cancelled+res.Rearmed > 0 {
			s.log.Info("cash position stale timers swept", zap.Int("fired", res.Fired),
				zap.Int("cancelled", res.Cancelled), zap.Int("rearmed", res.Rearmed))
		}
		if res.Fired+res.Cancelled < batch && res.Rearmed < batch {
			return total
		}
	}
}
