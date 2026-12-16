package ar08

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
)

// Reader is the slice of kafka.Reader the loop uses.
type Reader interface {
	FetchMessage(ctx context.Context) (kafka.Message, error)
	CommitMessages(ctx context.Context, msgs ...kafka.Message) error
	Close() error
}

// maxInboundAttempts bounds retries of a transient failure before the message is parked.
const maxInboundAttempts = 8

// Run consumes until ctx ends. A transient failure is retried with capped backoff; a message that is malformed, or still fails
// after maxInboundAttempts, is PARKED in ar08_inbound_dead_letters (never dropped) and only then committed, so one bad message
// cannot stall every later settlement, and an operator can replay it once the cause is fixed. If parking itself fails the
// message is NOT committed: it is re-fetched on the next start rather than lost.
func (h *Inbound) Run(ctx context.Context, r Reader, observe func(outcome string)) {
	for {
		m, err := r.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			h.deps.Log.Warn("inbound settlement fetch failed", zap.Error(err))
			sleep(ctx, 2*time.Second)
			continue
		}
		outcome, ok := h.process(ctx, m)
		if ctx.Err() != nil && !ok {
			return
		}
		if !ok {
			// Could not park the message either: leave it uncommitted and back off.
			sleep(ctx, 5*time.Second)
			continue
		}
		if err := r.CommitMessages(ctx, m); err != nil && ctx.Err() == nil {
			h.deps.Log.Warn("inbound settlement commit failed", zap.Error(err))
		}
		observe(outcome)
	}
}

// process handles one message to a final result. ok=false means it could neither be handled nor parked.
func (h *Inbound) process(ctx context.Context, m kafka.Message) (string, bool) {
	backoff := 500 * time.Millisecond
	var lastErr error
	for attempt := 1; attempt <= maxInboundAttempts; attempt++ {
		out, err := h.Handle(ctx, m.Value)
		switch {
		case err == nil:
			return out, true
		case errors.Is(err, ErrMalformedInbound):
			return h.park(ctx, m, err.Error(), attempt)
		}
		lastErr = err
		if ctx.Err() != nil {
			return "", false
		}
		h.deps.Log.Warn("inbound settlement handling failed; retrying", zap.Int("attempt", attempt), zap.Int64("offset", m.Offset), zap.Error(err))
		sleep(ctx, backoff)
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	return h.park(ctx, m, "transient failure persisted: "+lastErr.Error(), maxInboundAttempts)
}

func (h *Inbound) park(ctx context.Context, m kafka.Message, reason string, attempts int) (string, bool) {
	err := h.deps.DB.Pool.QueryRow(ctx, `INSERT INTO ar08_inbound_dead_letters (dead_letter_id, topic, partition_no, offset_no, message_value, reason, attempts)
		VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (topic, partition_no, offset_no) DO UPDATE SET attempts = EXCLUDED.attempts RETURNING dead_letter_id`,
		uuid.NewString(), m.Topic, m.Partition, m.Offset, m.Value, reason, attempts).Scan(new(string))
	if err != nil {
		h.deps.Log.Error("inbound settlement could not be parked in the dead-letter table", zap.Error(err))
		return "", false
	}
	h.deps.Log.Error("inbound settlement message parked in the dead-letter table; replay it once fixed",
		zap.String("topic", m.Topic), zap.Int64("offset", m.Offset), zap.String("reason", reason))
	return "DEAD_LETTERED", true
}

// ReplayDeadLetters re-runs every OPEN dead letter through Handle (idempotent by event id, so a replay of something that did
// get through is a harmless DUPLICATE) and marks the ones that succeed REPLAYED. It returns how many were replayed.
func (h *Inbound) ReplayDeadLetters(ctx context.Context) (int, error) {
	rows, err := h.deps.DB.Pool.Query(ctx, `SELECT dead_letter_id::text, message_value FROM ar08_inbound_dead_letters WHERE status = 'OPEN' ORDER BY created_at, offset_no`)
	if err != nil {
		return 0, err
	}
	type dl struct {
		id    string
		value []byte
	}
	var all []dl
	for rows.Next() {
		var d dl
		if err := rows.Scan(&d.id, &d.value); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	replayed := 0
	for _, d := range all {
		if _, err := h.Handle(ctx, d.value); err != nil {
			h.deps.Log.Warn("dead letter still fails on replay", zap.String("dead_letter_id", d.id), zap.Error(err))
			continue
		}
		if _, err := h.deps.DB.Pool.Exec(ctx, `UPDATE ar08_inbound_dead_letters SET status = 'REPLAYED', replayed_at = $2 WHERE dead_letter_id = $1`, d.id, h.deps.Now()); err != nil {
			return replayed, err
		}
		replayed++
	}
	return replayed, nil
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
