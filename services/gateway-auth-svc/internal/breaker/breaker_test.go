package breaker

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTest(threshold int, cooldown time.Duration) (*Breaker, *clock, *[]string) {
	c := &clock{t: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	var changes []string
	b := New(threshold, cooldown).WithClock(c.now).OnChange(func(s string) { changes = append(changes, s) })
	return b, c, &changes
}

func TestOpensOnlyAfterConsecutiveFailures(t *testing.T) {
	b, _, _ := newTest(3, 30*time.Second)
	b.Failure()
	b.Failure()
	b.Success() // an answer in between resets the count
	b.Failure()
	b.Failure()
	if !b.Allow() || b.State() != Closed {
		t.Fatalf("two consecutive failures must not open a threshold-3 breaker (state %s)", b.State())
	}
	b.Failure()
	if b.Allow() || b.State() != Open {
		t.Fatalf("third consecutive failure must open it (state %s)", b.State())
	}
}

func TestOpenSkipsCallsUntilCooldownThenProbesOnce(t *testing.T) {
	b, c, changes := newTest(1, 30*time.Second)
	b.Failure()
	if got := b.RetryAfter(); got != 30*time.Second {
		t.Fatalf("RetryAfter = %v, want the full cooldown", got)
	}
	c.advance(29 * time.Second)
	if b.Allow() {
		t.Fatal("must not call before the cooldown ends")
	}
	if got := b.RetryAfter(); got != time.Second {
		t.Fatalf("RetryAfter = %v, want the rest of the cooldown", got)
	}
	c.advance(time.Second)
	if !b.Allow() {
		t.Fatal("the first call after the cooldown is the probe")
	}
	if b.Allow() {
		t.Fatal("only one probe may be in flight")
	}
	b.Success()
	if !b.Allow() || b.State() != Closed {
		t.Fatalf("a successful probe closes the breaker (state %s)", b.State())
	}
	want := []string{Open, HalfOpen, Closed}
	if len(*changes) != len(want) {
		t.Fatalf("transitions %v, want %v", *changes, want)
	}
	for i := range want {
		if (*changes)[i] != want[i] {
			t.Fatalf("transitions %v, want %v", *changes, want)
		}
	}
}

func TestFailedProbeReopensForAnotherCooldown(t *testing.T) {
	b, c, _ := newTest(3, 10*time.Second)
	for i := 0; i < 3; i++ {
		b.Failure()
	}
	c.advance(10 * time.Second)
	if !b.Allow() {
		t.Fatal("probe expected")
	}
	b.Failure() // one failed probe is enough, no threshold count
	if b.Allow() || b.State() != Open || b.RetryAfter() != 10*time.Second {
		t.Fatalf("failed probe must reopen for a full cooldown (state %s, retry %v)", b.State(), b.RetryAfter())
	}
}

func TestConcurrentCallsAdmitOneProbe(t *testing.T) {
	b, c, _ := newTest(1, time.Second)
	b.Failure()
	c.advance(time.Second)
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.Allow() {
				admitted.Add(1)
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != 1 {
		t.Fatalf("%d calls admitted while half-open, want exactly 1", admitted.Load())
	}
}

func TestThresholdBelowOneIsOne(t *testing.T) {
	b, _, _ := newTest(0, time.Second)
	b.Failure()
	if b.State() != Open {
		t.Fatal("threshold 0 must behave as 1")
	}
}

func TestNilBreakerNeverTrips(t *testing.T) {
	var b *Breaker
	b.Failure()
	b.Success()
	if !b.Allow() || b.State() != Closed || b.RetryAfter() != 0 {
		t.Fatal("a nil breaker must admit every call")
	}
}
