package events

import (
	"context"
	"sync"
)

// Decider turns the result of a store write into the events it must announce. It runs INSIDE the store's database
// transaction, after the state change, so the events it returns are written to the transactional outbox in the same
// transaction as the change (they commit or roll back together).
type Decider func(result any) []PublishParams

// Intent is what a handler tells a store about the events a write must announce. A store that owns a database
// transaction (the Postgres stores) takes the intent and writes the events to the outbox atomically with the change.
// A store with no outbox (the in-memory stores used by tests and local runs) leaves it untaken, and the handler then
// publishes best-effort through the Publisher, as it did before the outbox existed.
type Intent struct {
	decide Decider
	mu     sync.Mutex
	taken  bool
}

type intentKey struct{}

// WithIntent attaches decide to ctx and returns the intent so the caller can tell afterwards whether a store took it.
func WithIntent(ctx context.Context, decide Decider) (context.Context, *Intent) {
	in := &Intent{decide: decide}
	return context.WithValue(ctx, intentKey{}, in), in
}

// IntentFrom returns the intent attached to ctx, or nil.
func IntentFrom(ctx context.Context) *Intent {
	in, _ := ctx.Value(intentKey{}).(*Intent)
	return in
}

// Params evaluates the decider against result. It does not mark the intent taken.
func (i *Intent) Params(result any) []PublishParams {
	if i == nil || i.decide == nil {
		return nil
	}
	return i.decide(result)
}

// MarkTaken records that a store wrote the events to its outbox.
func (i *Intent) MarkTaken() {
	i.mu.Lock()
	i.taken = true
	i.mu.Unlock()
}

// Taken reports whether a store wrote the events to its outbox.
func (i *Intent) Taken() bool {
	if i == nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.taken
}
