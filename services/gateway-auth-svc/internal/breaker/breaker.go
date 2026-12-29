// Package breaker stops the gateway from waiting on an optional dependency
// that has stopped answering (03-microservices §17.7 circuit breaker mandate).
//
// /verify calls carta-svc and commercial-account-svc on every gated request,
// each with a 2 s timeout. With either one down, every request in the estate
// waited out that timeout: the gateway walkthrough (15 Dec 2026) measured
// 3.7–4.0 s per allowed request with both down. A Tier 2 failure must not
// collapse a Tier 0 process, so after Threshold consecutive failures the
// breaker opens and the caller skips the dependency for Cooldown, exactly as
// it already does when the dependency answers with a failure — only at once.
// After the cooldown one probe call is let through (half-open): success closes
// the breaker, failure opens it for another cooldown.
//
// The breaker changes WHEN a failure is noticed, never WHAT the caller does
// about it: carta-svc still fails closed on writes and open on reads, and an
// unknown commercial plan is still omitted.
package breaker

import (
	"sync"
	"time"
)

// State names, also used as the metric label.
const (
	Closed   = "closed"
	Open     = "open"
	HalfOpen = "half_open"
)

// Breaker is safe for concurrent use. Build one with New. A nil *Breaker is
// valid and never trips: Allow is always true and the rest do nothing.
type Breaker struct {
	mu        sync.Mutex
	threshold int
	cooldown  time.Duration
	now       func() time.Time
	onChange  func(state string)

	failures  int
	openUntil time.Time
	state     string
	probing   bool
}

// New returns a closed breaker that opens after threshold consecutive
// failures and stays open for cooldown. threshold < 1 is treated as 1.
func New(threshold int, cooldown time.Duration) *Breaker {
	if threshold < 1 {
		threshold = 1
	}
	return &Breaker{threshold: threshold, cooldown: cooldown, now: time.Now, state: Closed}
}

// OnChange registers a callback for state transitions (logs, metrics). It is
// called with the lock released.
func (b *Breaker) OnChange(fn func(state string)) *Breaker {
	b.onChange = fn
	return b
}

// WithClock replaces the clock, for tests.
func (b *Breaker) WithClock(now func() time.Time) *Breaker {
	b.now = now
	return b
}

// Allow reports whether a call may go out now. While open it answers false
// until the cooldown ends, then lets exactly one probe through.
func (b *Breaker) Allow() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	switch b.state {
	case Closed:
		b.mu.Unlock()
		return true
	case Open:
		if b.now().Before(b.openUntil) {
			b.mu.Unlock()
			return false
		}
		b.state, b.probing = HalfOpen, true
		b.mu.Unlock()
		b.changed(HalfOpen)
		return true
	default: // half-open: one probe at a time
		if b.probing {
			b.mu.Unlock()
			return false
		}
		b.probing = true
		b.mu.Unlock()
		return true
	}
}

// Success records an answered call and closes the breaker.
func (b *Breaker) Success() {
	if b == nil {
		return
	}
	b.mu.Lock()
	was := b.state
	b.failures, b.probing, b.state = 0, false, Closed
	b.mu.Unlock()
	if was != Closed {
		b.changed(Closed)
	}
}

// Failure records an unanswered call (transport error, timeout, 5xx). A failed
// probe reopens at once; otherwise the breaker opens at the threshold.
func (b *Breaker) Failure() {
	if b == nil {
		return
	}
	b.mu.Lock()
	open := false
	switch {
	case b.state == HalfOpen:
		open = true
	case b.state == Closed:
		b.failures++
		open = b.failures >= b.threshold
	}
	if open {
		b.state, b.probing, b.openUntil = Open, false, b.now().Add(b.cooldown)
	}
	b.mu.Unlock()
	if open {
		b.changed(Open)
	}
}

// State is the current state name.
func (b *Breaker) State() string {
	if b == nil {
		return Closed
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// RetryAfter is how long until the breaker next lets a call through: the rest
// of the cooldown while open, zero otherwise.
func (b *Breaker) RetryAfter() time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != Open {
		return 0
	}
	if d := b.openUntil.Sub(b.now()); d > 0 {
		return d
	}
	return 0
}

func (b *Breaker) changed(state string) {
	if b.onChange != nil {
		b.onChange(state)
	}
}
