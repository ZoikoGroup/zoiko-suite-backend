package outbox

// Durable relay (Round 2 directive Q16, options A + B).
//
// The relay used to give up on a row after ten failed deliveries (about fifteen seconds at the polling interval), so
// any broker outage longer than that stranded committed events with no recovery path. It now behaves as follows:
//
//   - A row is delivered, retried for as long as the failure is recoverable, or quarantined. There is no total
//     retry cap: a transient failure (broker down, network, timeout) is retried with exponential backoff plus jitter
//     up to a configurable maximum interval, and the schedule (next_attempt_at) is stored in the row, so it survives
//     a restart and needs no busy loop.
//   - Rows are claimed under a lease (lease_owner, lease_until) in a short transaction; the broker call is made
//     outside any transaction. A relay that dies leaves a lease that simply expires, and another relay takes the
//     row over. A row is marked published only after the broker acknowledges it; if the acknowledgement is lost the
//     row is sent again (at-least-once, consumers de-duplicate on X-Event-ID). No exactly-once claim is made.
//   - Per-aggregate order is kept: a row is not claimed while an earlier unpublished row of the same aggregate
//     exists, and inside a batch a failure holds back the later rows of that aggregate.
//   - Backpressure: the batch is bounded, and after TripAfter consecutive failures the batch stops, the unsent claims
//     are released and the relay pauses (a circuit breaker whose pause grows with each consecutive trip) instead of
//     hammering a broker that is down.
//   - A permanent failure (see Permanent) is not retried: the row is quarantined with a reason and stays in the
//     table until an operator, having fixed the cause, redrives it through the audited requeue.
//
// Nothing here deletes or rewrites an event: the id, aggregate, type, tenant, entity and payload are never changed.

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Defaults for the retry schedule. They are settings, not limits on how long an event is retried.
const (
	DefaultBaseBackoff    = 2 * time.Second
	DefaultMaxBackoff     = 5 * time.Minute
	DefaultLease          = 2 * time.Minute
	DefaultPublishTimeout = 10 * time.Second
	DefaultTripAfter      = 3
	// maxBreakerPause bounds how long a tripped relay stays quiet between probes.
	maxBreakerPause = time.Minute
)

// Error classes recorded in last_error_class.
const (
	ClassTransient = "TRANSIENT"
	ClassPermanent = "PERMANENT"
)

// QuarantineLegacyStranded is the reason the migration gives to rows the old ten-attempt cap had already stranded.
const QuarantineLegacyStranded = "LEGACY_ATTEMPT_CAP_STRANDED"

type permanentError struct {
	err    error
	reason string
}

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marks a delivery error as one that retrying cannot fix (a payload the broker will never accept, a schema
// or authorization refusal). The relay quarantines such a row instead of retrying it.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// IsPermanent reports whether err was marked with Permanent.
// PermanentWithReason is Permanent with the quarantine_reason to record instead of the generic one.
func PermanentWithReason(err error, reason string) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err, reason: reason}
}

// quarantineReason is the reason recorded for a permanent error.
func quarantineReason(err error) string {
	var p *permanentError
	if errors.As(err, &p) && p.reason != "" {
		return p.reason
	}
	return "PERMANENT_DELIVERY_ERROR"
}

func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// Backoff is the delay before the next attempt after `failures` consecutive failures (failures >= 1): base doubled
// per failure, capped at max, then spread over [d/2, d] so many rows that failed together do not retry together.
// rnd returns a value in [0,1).
func Backoff(failures int, base, max time.Duration, rnd func() float64) time.Duration {
	if base <= 0 {
		base = DefaultBaseBackoff
	}
	if max < base {
		max = base
	}
	d := base
	for i := 1; i < failures && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	if rnd == nil {
		rnd = rand.Float64
	}
	half := d / 2
	return half + time.Duration(rnd()*float64(d-half))
}

// Relay delivers outbox_events rows to the broker. FOR UPDATE SKIP LOCKED plus the lease keep several replicas from
// delivering the same row at once.
type Relay struct {
	pool      PgxPool
	publisher Publisher
	interval  time.Duration
	batchSize int
	log       *zap.Logger

	owner          string
	baseBackoff    time.Duration
	maxBackoff     time.Duration
	lease          time.Duration
	publishTimeout time.Duration
	tripAfter      int
	rnd            func() float64

	mu        sync.Mutex
	trips     int
	pausedTil time.Time
}

// NewRelay constructs a Relay.
func NewRelay(pool PgxPool, publisher Publisher, interval time.Duration, batchSize int, log *zap.Logger) *Relay {
	if interval <= 0 {
		interval = 1500 * time.Millisecond
	}
	if batchSize <= 0 {
		batchSize = 50
	}
	if log == nil {
		log = zap.NewNop()
	}
	return &Relay{
		pool: pool, publisher: publisher, interval: interval, batchSize: batchSize, log: log,
		owner:       uuid.NewString(),
		baseBackoff: DefaultBaseBackoff, maxBackoff: DefaultMaxBackoff, lease: DefaultLease,
		publishTimeout: DefaultPublishTimeout, tripAfter: DefaultTripAfter, rnd: rand.Float64,
	}
}

// WithBackoff sets the retry schedule: the first retry waits about base, doubling up to max.
func (r *Relay) WithBackoff(base, max time.Duration) *Relay {
	if base > 0 {
		r.baseBackoff = base
	}
	if max > 0 {
		r.maxBackoff = max
	}
	return r
}

// WithLease sets how long a claimed row is held before another relay may take it over. It must comfortably exceed
// tripAfter * publish timeout, the longest a claim can be held before the batch stops.
func (r *Relay) WithLease(d time.Duration) *Relay {
	if d > 0 {
		r.lease = d
	}
	return r
}

// WithPublishTimeout bounds one broker call.
func (r *Relay) WithPublishTimeout(d time.Duration) *Relay {
	if d > 0 {
		r.publishTimeout = d
	}
	return r
}

// WithTripAfter sets how many consecutive failures stop a batch and pause the relay.
func (r *Relay) WithTripAfter(n int) *Relay {
	if n > 0 {
		r.tripAfter = n
	}
	return r
}

// Start runs the polling loop until ctx is cancelled. It also logs the backlog inventory at start and every five
// minutes, so a stranded or quarantined row is visible without anyone going looking.
func (r *Relay) Start(ctx context.Context) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	inv := time.NewTicker(5 * time.Minute)
	defer inv.Stop()
	r.log.Info("outbox relay started", zap.Duration("interval", r.interval), zap.Int("batch_size", r.batchSize),
		zap.Duration("base_backoff", r.baseBackoff), zap.Duration("max_backoff", r.maxBackoff), zap.Duration("lease", r.lease))
	r.logInventory(ctx)
	for {
		select {
		case <-ctx.Done():
			r.log.Info("outbox relay stopped")
			return
		case <-t.C:
			r.RelayOnce(ctx)
		case <-inv.C:
			r.logInventory(ctx)
		}
	}
}

type claimed struct {
	id, aggregateKey, eventType string
	aggregateID                 string
	payload                     []byte
	attempts                    int
}

// RelayOnce claims one bounded batch, delivers it and returns how many rows the broker acknowledged.
func (r *Relay) RelayOnce(ctx context.Context) int {
	if r.paused() {
		return 0
	}
	batch, err := r.claim(ctx)
	if err != nil {
		r.log.Error("outbox relay: claim failed", zap.Error(err))
		return 0
	}
	if len(batch) == 0 {
		r.resetBreaker()
		return 0
	}

	delivered, consecutive := 0, 0
	held := map[string]bool{} // aggregates whose earlier row failed in this batch: later rows wait
	tripped := false
	for _, p := range batch {
		if tripped || held[p.aggregateKey] {
			r.release(ctx, p.id)
			continue
		}
		pubCtx, cancel := context.WithTimeout(ctx, r.publishTimeout)
		pubErr := r.publisher.PublishOutbox(pubCtx, p.id, p.aggregateID, p.payload)
		cancel()
		if pubErr == nil {
			consecutive = 0
			delivered++
			r.markPublished(ctx, p)
			continue
		}
		consecutive++
		held[p.aggregateKey] = true
		r.markFailed(ctx, p, pubErr)
		if consecutive >= r.tripAfter {
			tripped = true
		}
	}
	if tripped {
		r.trip()
	} else if delivered > 0 {
		r.resetBreaker()
	}
	return delivered
}

func (r *Relay) paused() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Before(r.pausedTil)
}

func (r *Relay) resetBreaker() {
	r.mu.Lock()
	r.trips, r.pausedTil = 0, time.Time{}
	r.mu.Unlock()
}

func (r *Relay) trip() {
	r.mu.Lock()
	r.trips++
	pause := Backoff(r.trips, r.interval, maxBreakerPause, r.rnd)
	r.pausedTil = time.Now().Add(pause)
	trips := r.trips
	r.mu.Unlock()
	r.log.Warn("outbox relay: consecutive delivery failures, pausing", zap.Int("trips", trips), zap.Duration("pause", pause))
}

// scoped runs fn in a transaction that declares the relay scope (outbox_events is under FORCE RLS and the relay
// drains every tenant). Finalizing writes use a context that outlives shutdown, so an acknowledged delivery is not
// left unrecorded just because the process is stopping.
func (r *Relay) scoped(ctx context.Context, fn func(ctx context.Context, exec func(sql string, args ...any) (int64, error)) error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.outbox_relay', 'true', true)"); err != nil {
		return fmt.Errorf("set relay scope: %w", err)
	}
	exec := func(sql string, args ...any) (int64, error) {
		tag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			return 0, err
		}
		return tag.RowsAffected(), nil
	}
	if err := fn(ctx, exec); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *Relay) finalCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func (r *Relay) claim(ctx context.Context) ([]claimed, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.outbox_relay', 'true', true)"); err != nil {
		return nil, fmt.Errorf("set relay scope: %w", err)
	}
	rows, err := tx.Query(ctx, `
		WITH due AS (
			SELECT e.outbox_event_id
			FROM outbox_events e
			WHERE e.published_at IS NULL
			  AND e.quarantined_at IS NULL
			  AND e.next_attempt_at <= clock_timestamp()
			  AND (e.lease_until IS NULL OR e.lease_until < clock_timestamp())
			  AND NOT EXISTS (
			      SELECT 1 FROM outbox_events p
			      WHERE p.tenant_id = e.tenant_id AND p.aggregate_type = e.aggregate_type
			        AND p.aggregate_id = e.aggregate_id AND p.published_at IS NULL
			        AND (p.created_at, p.outbox_event_id) < (e.created_at, e.outbox_event_id))
			ORDER BY e.next_attempt_at ASC, e.created_at ASC, e.outbox_event_id ASC
			LIMIT $1
			FOR UPDATE OF e SKIP LOCKED)
		UPDATE outbox_events o
		   SET lease_owner = $2, lease_until = clock_timestamp() + make_interval(secs => $3)
		  FROM due
		 WHERE o.outbox_event_id = due.outbox_event_id
		RETURNING o.outbox_event_id::text, o.tenant_id::text || '/' || o.aggregate_type || '/' || o.aggregate_id,
		          o.aggregate_id, o.event_type, o.payload, o.publish_attempts, o.created_at`,
		r.batchSize, r.owner, r.lease.Seconds())
	if err != nil {
		return nil, err
	}
	type withTime struct {
		claimed
		created time.Time
	}
	var got []withTime
	for rows.Next() {
		var w withTime
		if err := rows.Scan(&w.id, &w.aggregateKey, &w.aggregateID, &w.eventType, &w.payload, &w.attempts, &w.created); err != nil {
			rows.Close()
			return nil, err
		}
		got = append(got, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	// RETURNING has no order; deliver each aggregate's rows oldest first.
	for i := 1; i < len(got); i++ {
		for j := i; j > 0 && (got[j].created.Before(got[j-1].created) ||
			(got[j].created.Equal(got[j-1].created) && got[j].id < got[j-1].id)); j-- {
			got[j], got[j-1] = got[j-1], got[j]
		}
	}
	out := make([]claimed, len(got))
	for i := range got {
		out[i] = got[i].claimed
	}
	return out, nil
}

// release gives a claimed row back untouched (no attempt is counted).
func (r *Relay) release(ctx context.Context, id string) {
	fc, cancel := r.finalCtx(ctx)
	defer cancel()
	err := r.scoped(fc, func(c context.Context, exec func(string, ...any) (int64, error)) error {
		_, err := exec(`UPDATE outbox_events SET lease_owner = NULL, lease_until = NULL
			WHERE outbox_event_id = $1::uuid AND lease_owner = $2 AND published_at IS NULL`, id, r.owner)
		return err
	})
	if err != nil {
		r.log.Warn("outbox relay: release failed (the lease will expire)", zap.String("outbox_event_id", id), zap.Error(err))
	}
}

func (r *Relay) markPublished(ctx context.Context, p claimed) {
	fc, cancel := r.finalCtx(ctx)
	defer cancel()
	var n int64
	err := r.scoped(fc, func(c context.Context, exec func(string, ...any) (int64, error)) error {
		var err error
		n, err = exec(`UPDATE outbox_events SET published_at = clock_timestamp(), lease_owner = NULL, lease_until = NULL
			WHERE outbox_event_id = $1::uuid AND lease_owner = $2 AND published_at IS NULL`, p.id, r.owner)
		return err
	})
	switch {
	case err != nil:
		// The broker acknowledged but the row is not marked: it is re-sent when its lease expires (at-least-once).
		r.log.Error("outbox relay: mark published failed; the event will be re-sent", zap.String("outbox_event_id", p.id), zap.Error(err))
	case n == 0:
		r.log.Warn("outbox relay: lease was lost before the delivery was recorded; another relay may send it again",
			zap.String("outbox_event_id", p.id))
	}
}

func (r *Relay) markFailed(ctx context.Context, p claimed, pubErr error) {
	fc, cancel := r.finalCtx(ctx)
	defer cancel()
	msg := pubErr.Error()
	var err error
	if IsPermanent(pubErr) {
		err = r.scoped(fc, func(c context.Context, exec func(string, ...any) (int64, error)) error {
			_, err := exec(`UPDATE outbox_events
				   SET publish_attempts = publish_attempts + 1, last_error = $3, last_error_class = $4,
				       quarantined_at = clock_timestamp(), quarantine_reason = $5, lease_owner = NULL, lease_until = NULL
				 WHERE outbox_event_id = $1::uuid AND lease_owner = $2 AND published_at IS NULL`,
				p.id, r.owner, msg, ClassPermanent, quarantineReason(pubErr))
			return err
		})
		r.log.Error("outbox relay: event quarantined (permanent delivery error); it needs an operator redrive",
			zap.String("outbox_event_id", p.id), zap.String("event_type", p.eventType), zap.Error(pubErr))
	} else {
		delay := Backoff(p.attempts+1, r.baseBackoff, r.maxBackoff, r.rnd)
		err = r.scoped(fc, func(c context.Context, exec func(string, ...any) (int64, error)) error {
			_, err := exec(`UPDATE outbox_events
				   SET publish_attempts = publish_attempts + 1, last_error = $3, last_error_class = $4,
				       next_attempt_at = clock_timestamp() + make_interval(secs => $5), lease_owner = NULL, lease_until = NULL
				 WHERE outbox_event_id = $1::uuid AND lease_owner = $2 AND published_at IS NULL`,
				p.id, r.owner, msg, ClassTransient, delay.Seconds())
			return err
		})
		r.log.Warn("outbox relay: publish failed, will retry", zap.String("outbox_event_id", p.id),
			zap.String("event_type", p.eventType), zap.Int("attempt", p.attempts+1), zap.Duration("retry_in", delay), zap.Error(pubErr))
	}
	if err != nil {
		r.log.Error("outbox relay: recording the failed attempt failed (the lease will expire)", zap.String("outbox_event_id", p.id), zap.Error(err))
	}
}

// Inventory is the relay-scope (all tenants) state of the backlog. It is what the stranded-row inventory and the
// alerts (oldest pending age, backlog growth, quarantine) read.
type Inventory struct {
	Pending                 int64  `json:"pending"`
	Due                     int64  `json:"due"`
	Leased                  int64  `json:"leased"`
	Quarantined             int64  `json:"quarantined"`
	LegacyStranded          int64  `json:"legacy_stranded"`
	BlockedBehindQuarantine int64  `json:"blocked_behind_quarantine"`
	MaxAttempts             int64  `json:"max_attempts"`
	OldestPendingAgeSeconds *int64 `json:"oldest_pending_age_seconds"`
}

// Inventory counts the unpublished backlog across every tenant. Pending includes quarantined rows.
func (r *Relay) Inventory(ctx context.Context) (Inventory, error) {
	var inv Inventory
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return inv, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.outbox_relay', 'true', true)"); err != nil {
		return inv, err
	}
	err = tx.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE quarantined_at IS NULL AND next_attempt_at <= clock_timestamp()
		                          AND (lease_until IS NULL OR lease_until < clock_timestamp())),
		       count(*) FILTER (WHERE lease_until IS NOT NULL AND lease_until >= clock_timestamp()),
		       count(*) FILTER (WHERE quarantined_at IS NOT NULL),
		       count(*) FILTER (WHERE quarantine_reason = $1),
		       count(*) FILTER (WHERE quarantined_at IS NULL AND EXISTS (
		            SELECT 1 FROM outbox_events q WHERE q.tenant_id = e.tenant_id AND q.aggregate_type = e.aggregate_type
		              AND q.aggregate_id = e.aggregate_id AND q.quarantined_at IS NOT NULL AND q.published_at IS NULL
		              AND (q.created_at, q.outbox_event_id) < (e.created_at, e.outbox_event_id))),
		       COALESCE(max(publish_attempts), 0),
		       floor(extract(epoch FROM clock_timestamp() - min(created_at)))::bigint
		FROM outbox_events e
		WHERE published_at IS NULL`, QuarantineLegacyStranded).
		Scan(&inv.Pending, &inv.Due, &inv.Leased, &inv.Quarantined, &inv.LegacyStranded,
			&inv.BlockedBehindQuarantine, &inv.MaxAttempts, &inv.OldestPendingAgeSeconds)
	return inv, err
}

func (r *Relay) logInventory(ctx context.Context) {
	inv, err := r.Inventory(ctx)
	if err != nil {
		r.log.Warn("outbox relay: inventory unavailable", zap.Error(err))
		return
	}
	fields := []zap.Field{
		zap.Int64("pending", inv.Pending), zap.Int64("due", inv.Due), zap.Int64("leased", inv.Leased),
		zap.Int64("quarantined", inv.Quarantined), zap.Int64("legacy_stranded", inv.LegacyStranded),
		zap.Int64("blocked_behind_quarantine", inv.BlockedBehindQuarantine), zap.Int64("max_attempts", inv.MaxAttempts),
	}
	if inv.OldestPendingAgeSeconds != nil {
		fields = append(fields, zap.Int64("oldest_pending_age_seconds", *inv.OldestPendingAgeSeconds))
	}
	if inv.Quarantined > 0 {
		r.log.Warn("outbox backlog: events are quarantined and need an operator redrive", fields...)
		return
	}
	r.log.Info("outbox backlog", fields...)
}
