// Package outbox drains the transactional outbox to Kafka. The store decides
// that an event HAPPENED, in the same transaction as the state change; this
// package decides when it is DELIVERED. Delivery may fail and be retried; the
// fact is not allowed to be lost.
package outbox

import (
	"context"
	"time"

	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/store"
)

type Claimer interface {
	ClaimOutbox(ctx context.Context, limit int, fn func([]store.OutboxRecord) error) error
}

// Writer is the one method the relay needs from *kafka.Writer.
type Writer interface {
	WriteMessages(ctx context.Context, msgs ...kafka.Message) error
}

const (
	DefaultBatchSize = 100
	DefaultInterval  = 500 * time.Millisecond
)

type Relay struct {
	store     Claimer
	writer    Writer
	log       *zap.Logger
	batchSize int
	interval  time.Duration
}

func NewRelay(s Claimer, w Writer, log *zap.Logger) *Relay {
	return &Relay{store: s, writer: w, log: log, batchSize: DefaultBatchSize, interval: DefaultInterval}
}

// DrainOnce claims one batch and publishes it, returning how many were sent.
func (r *Relay) DrainOnce(ctx context.Context) (int, error) {
	published := 0
	err := r.store.ClaimOutbox(ctx, r.batchSize, func(recs []store.OutboxRecord) error {
		msgs := make([]kafka.Message, 0, len(recs))
		for _, rec := range recs {
			msgs = append(msgs, kafka.Message{Key: []byte(rec.Key), Value: rec.Body})
		}
		if err := r.writer.WriteMessages(ctx, msgs...); err != nil {
			return err
		}
		published = len(recs)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return published, nil
}

// Run drains until ctx is cancelled; a full batch loops again without waiting.
func (r *Relay) Run(ctx context.Context) {
	r.log.Info("outbox relay started")
	for {
		n, err := r.DrainOnce(ctx)
		if ctx.Err() != nil {
			r.log.Info("outbox relay stopped")
			return
		}
		if err != nil {
			r.log.Error("outbox drain failed", zap.Error(err))
		}
		if n == r.batchSize && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			r.log.Info("outbox relay stopped")
			return
		case <-time.After(r.interval):
		}
	}
}
