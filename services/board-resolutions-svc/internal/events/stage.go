package events

import (
	"context"
	"strings"
	"sync"
)

// Staging: how an event reaches the transactional outbox in the SAME transaction as the state change it announces.
//
// A handler cannot build most payloads until the store has returned the changed aggregate, but the event must be
// written before that transaction commits. So the handler STAGES the event on the request context before it calls the
// store, with a payload function that is given the store's result; the store, at its commit point, calls
// Unit.Stage's rows into outbox_events inside the transaction and then commits. If the store call fails the
// transaction rolls back and no event exists. If the store has no transaction to write into (a test double), the
// handler's Settle publishes whatever was left unstaged straight to the broker, as the service always did: that
// fallback is logged and is never taken by PgStore.
type PayloadFunc func(result any) (payload any, emit bool)

// Staged is one event waiting for the commit of the next store write on the same context.
type Staged struct {
	Params  PublishParams
	Payload PayloadFunc // nil: the store's result is the payload
	done    bool
}

// Unit is the set of events staged for one request.
type Unit struct {
	mu     sync.Mutex
	staged []*Staged
}

type unitKey struct{}

// WithUnit returns a context carrying u.
func WithUnit(ctx context.Context, u *Unit) context.Context { return context.WithValue(ctx, unitKey{}, u) }

// UnitFrom returns the unit on ctx, or nil.
func UnitFrom(ctx context.Context) *Unit {
	u, _ := ctx.Value(unitKey{}).(*Unit)
	return u
}

// Stage adds an event to the unit.
func (u *Unit) Stage(s *Staged) {
	u.mu.Lock()
	u.staged = append(u.staged, s)
	u.mu.Unlock()
}

// Pending is a snapshot of the events not yet written to the outbox.
func (u *Unit) Pending() []*Staged {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []*Staged
	for _, s := range u.staged {
		if !s.done {
			out = append(out, s)
		}
	}
	return out
}

// MarkDone records that s has been written to the outbox (or deliberately skipped).
func (u *Unit) MarkDone(s *Staged) {
	u.mu.Lock()
	s.done = true
	u.mu.Unlock()
}

// Resolve returns the payload s carries for result, and whether it is to be emitted.
func (s *Staged) Resolve(result any) (any, bool) {
	if s.Payload == nil {
		return result, true
	}
	return s.Payload(result)
}

// AggregateType is the ordering group of an event: events of one aggregate are delivered in the order they were written.
func AggregateType(eventType string) string {
	head, _, _ := strings.Cut(eventType, ".")
	switch head {
	case "meeting":
		return "board_meeting"
	case "resolution":
		return "board_resolution"
	case "voting_policy":
		return "board_voting_policy"
	case "identity_binding":
		return "board_identity_binding"
	case "containment":
		return "board_containment_switch"
	}
	return "board_" + head
}
