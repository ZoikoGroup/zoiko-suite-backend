package notifier

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/store"
)

// Claimer is the store side of the relay.
type Claimer interface {
	ClaimNotifications(ctx context.Context, limit int,
		deliver func(context.Context, domain.Notification) (store.DeliveryOutcome, string)) (int, error)
}

// Sender delivers one notice.
type Sender interface {
	Send(ctx context.Context, n domain.Notification) (store.DeliveryOutcome, string)
}

const (
	DefaultBatch    = 20
	DefaultInterval = 5 * time.Second
)

// Relay drains owed notices to notification-svc until its context ends.
type Relay struct {
	Store    Claimer
	Sender   Sender
	Log      *zap.Logger
	Batch    int
	Interval time.Duration
}

// DrainOnce delivers one batch and returns how many were delivered.
func (r *Relay) DrainOnce(ctx context.Context) (int, error) {
	batch := r.Batch
	if batch <= 0 {
		batch = DefaultBatch
	}
	return r.Store.ClaimNotifications(ctx, batch, func(ctx context.Context, n domain.Notification) (store.DeliveryOutcome, string) {
		out, code := r.Sender.Send(ctx, n)
		if out != store.Delivered {
			// The notice carries no personal data; the key and code are safe to log.
			r.Log.Warn("notification not delivered", zap.String("key", n.Key), zap.Int("outcome", int(out)), zap.String("code", code))
		}
		return out, code
	})
}

func (r *Relay) Run(ctx context.Context) {
	iv := r.Interval
	if iv <= 0 {
		iv = DefaultInterval
	}
	r.Log.Info("notification relay started")
	for {
		if n, err := r.DrainOnce(ctx); err != nil && ctx.Err() == nil {
			r.Log.Error("notification drain failed", zap.Error(err))
		} else if n > 0 {
			r.Log.Info("notifications delivered", zap.Int("count", n))
		}
		select {
		case <-ctx.Done():
			r.Log.Info("notification relay stopped")
			return
		case <-time.After(iv):
		}
	}
}
