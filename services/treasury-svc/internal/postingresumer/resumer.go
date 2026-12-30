// Package postingresumer resumes what a settled transfer or a returned payment still owes the books, as treasury's own
// workload, without a person pressing anything (tracker TR-05b3; CTO directive ZS-FIN-CTO-003 Q12, ZS-FIN-CTO-002 T8;
// SPEC_DEVIATIONS B51).
//
// Each pass:
//
//  1. Alerts, once each, transfers still not COMPLETED longer than OverdueAfter after they settled (a Warn log, a
//     counter, and treasury-transfer.became-posting-overdue from the outbox). This runs even with the resumer switched off.
//  2. Works due items of the queue (migration 000038), one at a time: claim it under a lease (another instance cannot
//     take it meanwhile), run the transfer's remaining steps or retry the return's correction through the handler,
//     then record how it ended and when to try again. An outage backs off exponentially from RetryBase to RetryMax;
//     work held on something a person or another service must fix is looked at every RetryMax; a return that needs a
//     person waits for one.
//
// The queue is kept by the database: a settlement, a leg's bank evidence, or a person's correction attempt makes the
// work due at once, so the pass after it (at most Interval later) attempts it.
package postingresumer

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

// Store is the queue — see internal/store/tr05b3_posting_work.go.
type Store interface {
	DuePostingWork(ctx context.Context, limit int) ([]domain.PostingWorkKey, error)
	ClaimPostingWork(ctx context.Context, k domain.PostingWorkKey, owner string, lease time.Duration) (*domain.PostingWork, error)
	FinishPostingWork(ctx context.Context, w *domain.PostingWork, f domain.PostingWorkFinish) (bool, error)
	AlertOverduePostings(ctx context.Context, after time.Duration, limit int) ([]domain.OverduePosting, error)
}

// Driver runs the work — see internal/handler/tr05b3_posting_resumer.go.
type Driver interface {
	ResumeTransferPosting(ctx context.Context, tenantID, transferID string) error
	RetryReturnCorrection(ctx context.Context, tenantID, transferID, returnID, accountableActor string) (*domain.TransferReturn, error)
}

// Config is the resumer's part of config.PostingResumerConfig.
type Config struct {
	Enabled      bool
	Interval     time.Duration
	OverdueAfter time.Duration
	RetryBase    time.Duration
	RetryMax     time.Duration
}

// Lease is how long a claimed item is kept from other instances. An attempt is cut off well before it ends, so a slow
// downstream cannot let a second instance start the same work while the first is still in it.
const Lease = 2 * time.Minute

// attemptTimeout bounds one attempt inside its lease; finishTimeout bounds recording it.
const (
	attemptTimeout = Lease - 30*time.Second
	finishTimeout  = 10 * time.Second
)

// batch bounds one scan; a pass that fills it scans again at once.
const batch = 100

// Metrics counts what the resumer did. Nil fields are not counted.
type Metrics struct {
	Attempts      *prometheus.CounterVec // kind, outcome
	OverdueAlerts prometheus.Counter
	Failures      prometheus.Counter
}

// NewMetrics registers the resumer's counters with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	labels := prometheus.Labels{"service": "treasury-svc"}
	m := &Metrics{
		Attempts: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "treasury_posting_resumer_attempts_total",
			Help: "Posting resumer attempts by kind (TRANSFER_POSTING, RETURN_CORRECTION) and outcome.", ConstLabels: labels},
			[]string{"kind", "outcome"}),
		OverdueAlerts: prometheus.NewCounter(prometheus.CounterOpts{Name: "treasury_posting_overdue_alerts_total",
			Help: "Settled cross-entity transfers alerted as not posted within TREASURY_POSTING_OVERDUE_AFTER.", ConstLabels: labels}),
		Failures: prometheus.NewCounter(prometheus.CounterOpts{Name: "treasury_posting_resumer_failures_total",
			Help: "Posting resumer passes or steps that stopped on a store error, or lost their lease.", ConstLabels: labels}),
	}
	reg.MustRegister(m.Attempts, m.OverdueAlerts, m.Failures)
	return m
}

type Resumer struct {
	store   Store
	driver  Driver
	cfg     Config
	metrics *Metrics
	log     *zap.Logger
	owner   string
	jitter  func() float64
}

// New builds a resumer. owner names this instance in the leases it takes (host and process, plus a random part).
func New(store Store, driver Driver, cfg Config, metrics *Metrics, log *zap.Logger) *Resumer {
	if metrics == nil {
		metrics = &Metrics{}
	}
	host, _ := os.Hostname()
	return &Resumer{store: store, driver: driver, cfg: cfg, metrics: metrics, log: log,
		owner:  fmt.Sprintf("%s/%d/%s", host, os.Getpid(), uuid.NewString()[:8]),
		jitter: rand.Float64}
}

// Run passes every Interval until ctx is cancelled. Work in progress when it stops keeps its lease until the lease
// expires; another instance (or the next process) then takes it.
func (r *Resumer) Run(ctx context.Context) {
	if r.cfg.Enabled {
		r.log.Info("posting resumer running", zap.String("owner", r.owner), zap.Duration("interval", r.cfg.Interval),
			zap.Duration("overdue_after", r.cfg.OverdueAfter))
	} else {
		r.log.Warn("posting resumer is off (TREASURY_POSTING_RESUMER=off): settled transfers wait for Execute and pending return corrections for a person; overdue transfers are still alerted")
	}
	t := time.NewTicker(r.cfg.Interval)
	defer t.Stop()
	for {
		r.PassOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PassOnce alerts overdue transfers, then, when enabled, works every due item.
func (r *Resumer) PassOnce(ctx context.Context) {
	r.alertOverdue(ctx)
	if !r.cfg.Enabled {
		return
	}
	for ctx.Err() == nil {
		keys, err := r.store.DuePostingWork(ctx, batch)
		if err != nil {
			r.failed(ctx, "posting resumer: due work scan failed", err)
			return
		}
		for _, k := range keys {
			if ctx.Err() != nil {
				return
			}
			r.workOne(ctx, k)
		}
		if len(keys) < batch {
			return
		}
	}
}

func (r *Resumer) alertOverdue(ctx context.Context) {
	for ctx.Err() == nil {
		alerted, err := r.store.AlertOverduePostings(ctx, r.cfg.OverdueAfter, batch)
		for _, o := range alerted {
			if r.metrics.OverdueAlerts != nil {
				r.metrics.OverdueAlerts.Inc()
			}
			r.log.Warn("treasury transfer posting overdue: settled and not yet posted, paired and completed",
				zap.String("tenant_id", o.TenantID), zap.String("transfer_id", o.TransferID), zap.String("status", o.Status),
				zap.Time("settled_at", o.DueSince), zap.Duration("overdue_after", o.OverdueAfter),
				zap.Int("attempts", o.Attempts), zap.String("last_outcome", o.LastOutcome))
		}
		if err != nil {
			r.failed(ctx, "posting resumer: overdue alert failed", err)
			return
		}
		if len(alerted) < batch {
			return
		}
	}
}

func (r *Resumer) failed(ctx context.Context, msg string, err error) {
	if ctx.Err() != nil {
		return
	}
	if r.metrics.Failures != nil {
		r.metrics.Failures.Inc()
	}
	r.log.Error(msg, zap.Error(err))
}

// workOne claims k, attempts it and records the outcome.
func (r *Resumer) workOne(ctx context.Context, k domain.PostingWorkKey) {
	w, err := r.store.ClaimPostingWork(ctx, k, r.owner, Lease)
	if err != nil {
		r.failed(ctx, "posting resumer: claim failed", err)
		return
	}
	if w == nil {
		return // taken or finished meanwhile
	}
	actx, cancel := context.WithTimeout(ctx, attemptTimeout)
	f := r.attempt(actx, w)
	cancel()
	if ctx.Err() != nil {
		return // shutting down: the lease lapses and the work is taken again
	}
	if r.metrics.Attempts != nil {
		r.metrics.Attempts.WithLabelValues(w.Kind, f.Outcome).Inc()
	}
	fctx, fcancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer fcancel()
	ok, err := r.store.FinishPostingWork(fctx, w, f)
	switch {
	case err != nil:
		r.failed(ctx, "posting resumer: recording the attempt failed (the lease lapses and it is attempted again)", err)
	case !ok:
		r.failed(ctx, "posting resumer: lease lost during the attempt", errors.New(w.Kind+" "+w.SubjectID))
	default:
		r.log.Info("posting resumer attempt", zap.String("tenant_id", w.TenantID), zap.String("kind", w.Kind),
			zap.String("subject_id", w.SubjectID), zap.String("outcome", f.Outcome), zap.Duration("next_in", f.Delay))
	}
}

// attempt runs w and says how it ended.
func (r *Resumer) attempt(ctx context.Context, w *domain.PostingWork) domain.PostingWorkFinish {
	switch w.Kind {
	case domain.PostingWorkTransfer:
		err := r.driver.ResumeTransferPosting(ctx, w.TenantID, w.TransferID)
		if err == nil {
			return domain.PostingWorkFinish{Outcome: domain.ResumeCompleted, Delay: r.cfg.RetryMax}
		}
		return r.failure(w, err)
	case domain.PostingWorkReturn:
		ret, err := r.driver.RetryReturnCorrection(ctx, w.TenantID, w.TransferID, w.SubjectID, w.AccountableActor)
		if err != nil {
			f := r.failure(w, err)
			// No person to act for, or that person may no longer run it: only a person can move it on.
			f.Wait = errors.Is(err, domain.ErrNoAccountableActor) || errors.Is(err, domain.ErrAuthorizationDenied)
			return f
		}
		switch {
		case ret.Status == domain.ReturnReconciled:
			return domain.PostingWorkFinish{Outcome: domain.ResumeReconciled, Delay: r.cfg.RetryMax}
		case ret.Status == domain.ReturnCorrectionPending && domain.ReturnPendingRetryable(ret.CorrectionPendingReason):
			return domain.PostingWorkFinish{Outcome: "pending_" + strings.ToLower(ret.CorrectionPendingReason),
				Detail: ret.CorrectionPendingDetail, Delay: r.backoff(w)}
		default:
			// Pending on a reason a person must deal with: the queue already waits (migration 000038).
			return domain.PostingWorkFinish{Outcome: "pending_" + strings.ToLower(ret.CorrectionPendingReason),
				Detail: ret.CorrectionPendingDetail, Delay: r.cfg.RetryMax, Wait: true}
		}
	}
	return domain.PostingWorkFinish{Outcome: "unknown_kind", Detail: w.Kind, Delay: r.cfg.RetryMax}
}

func (r *Resumer) failure(w *domain.PostingWork, err error) domain.PostingWorkFinish {
	code, retryable := domain.ClassifyResume(err)
	f := domain.PostingWorkFinish{Outcome: code, Detail: err.Error(), Delay: r.cfg.RetryMax}
	if retryable {
		f.Delay = r.backoff(w)
	}
	return f
}

func (r *Resumer) backoff(w *domain.PostingWork) time.Duration {
	return domain.PostingRetryDelay(w.Attempts+1, r.cfg.RetryBase, r.cfg.RetryMax, r.jitter())
}
