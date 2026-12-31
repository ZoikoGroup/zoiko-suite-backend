package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// scriptPub answers each delivery from a function, so a test scripts the broker.
type scriptPub struct {
	fn    func(id string) error
	calls []string
}

func (p *scriptPub) PublishOutbox(_ context.Context, id, _ string, _ []byte) error {
	p.calls = append(p.calls, id)
	return p.fn(id)
}

func seedOutbox(t *testing.T, pool *pgxpool.Pool, aggregateID, eventType string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `
		INSERT INTO outbox_events (aggregate_type, aggregate_id, event_type, tenant_id, legal_entity_id, payload)
		VALUES ('contract', $1, $2, 'tenant-a', 'le-us', '{"k":"v"}'::jsonb)
		RETURNING outbox_event_id::text`, aggregateID, eventType).Scan(&id); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// distinct created_at per row so per-aggregate order is unambiguous
	time.Sleep(2 * time.Millisecond)
	return id
}

func makeDue(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET next_attempt_at = now() - interval '1 second' WHERE published_at IS NULL`); err != nil {
		t.Fatal(err)
	}
}

type outboxState struct {
	Attempts     int
	Published    bool
	Quarantined  bool
	Reason       *string
	Class        *string
	LeaseOwner   *string
	NextInFuture bool
}

func stateOf(t *testing.T, pool *pgxpool.Pool, id string) outboxState {
	t.Helper()
	var s outboxState
	if err := pool.QueryRow(context.Background(), `
		SELECT publish_attempts, published_at IS NOT NULL, quarantined_at IS NOT NULL, quarantine_reason,
		       last_error_class, lease_owner, next_attempt_at > clock_timestamp()
		FROM outbox_events WHERE outbox_event_id::text = $1`, id).
		Scan(&s.Attempts, &s.Published, &s.Quarantined, &s.Reason, &s.Class, &s.LeaseOwner, &s.NextInFuture); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBackoff_DoublesIsCappedAndJittered(t *testing.T) {
	base, max := 2*time.Second, 5*time.Minute
	full := func() float64 { return 0.999999 }
	zero := func() float64 { return 0 }
	if d := outbox.Backoff(1, base, max, full); d < time.Second || d > base {
		t.Fatalf("first retry %v, want within [1s,2s]", d)
	}
	if d := outbox.Backoff(3, base, max, full); d < 4*time.Second || d > 8*time.Second {
		t.Fatalf("third retry %v, want within [4s,8s]", d)
	}
	// far beyond the old cap: never above the maximum, never below half of it, and never overflows
	for _, n := range []int{10, 15, 50, 1000, 1 << 30} {
		hi, lo := outbox.Backoff(n, base, max, full), outbox.Backoff(n, base, max, zero)
		if hi > max || lo < max/2 {
			t.Fatalf("failures=%d: got [%v,%v], want within [%v,%v]", n, lo, hi, max/2, max)
		}
	}
	if a, b := outbox.Backoff(8, base, max, func() float64 { return 0.1 }), outbox.Backoff(8, base, max, func() float64 { return 0.9 }); a >= b {
		t.Fatalf("no jitter: %v %v", a, b)
	}
}

// The old relay gave up after ten attempts. A recoverable failure is now retried for as long as it takes, and the
// event is delivered, unchanged, once the broker is back.
func TestDurableRelay_RetriesBeyondTheOldCapAndThenDelivers(t *testing.T) {
	pool := openTestPool(t)
	id := seedOutbox(t, pool, "c-1", "contract.created")
	down := &scriptPub{fn: func(string) error { return errors.New("broker down") }}

	for i := 0; i < 25; i++ { // a fresh relay each time: the schedule lives in the row, not in the process
		makeDue(t, pool)
		outbox.NewRelay(pool, down, time.Second, 10, zap.NewNop()).RelayOnce(context.Background())
	}
	st := stateOf(t, pool, id)
	if st.Attempts != 25 || st.Published || st.Quarantined || st.Class == nil || *st.Class != "TRANSIENT" {
		t.Fatalf("after 25 failures: %+v (it must still be retrying, not stranded)", st)
	}
	if st.LeaseOwner != nil {
		t.Fatalf("a failed attempt left its lease: %v", *st.LeaseOwner)
	}

	up := &scriptPub{fn: func(string) error { return nil }}
	makeDue(t, pool)
	if n := outbox.NewRelay(pool, up, time.Second, 10, zap.NewNop()).RelayOnce(context.Background()); n != 1 || len(up.calls) != 1 || up.calls[0] != id {
		t.Fatalf("delivery after recovery: %d %v (want the original event id %s)", n, up.calls, id)
	}
	if st := stateOf(t, pool, id); !st.Published || st.LeaseOwner != nil {
		t.Fatalf("after delivery: %+v", st)
	}
}

// A failed row waits on its stored schedule: a relay that polls straight away does not call the broker again.
func TestDurableRelay_AFailedRowWaitsForItsStoredSchedule(t *testing.T) {
	pool := openTestPool(t)
	id := seedOutbox(t, pool, "c-1", "contract.created")
	pub := &scriptPub{fn: func(string) error { return errors.New("broker down") }}
	r := outbox.NewRelay(pool, pub, time.Second, 10, zap.NewNop()).WithBackoff(time.Minute, time.Hour).WithTripAfter(100)

	r.RelayOnce(context.Background())
	if st := stateOf(t, pool, id); st.Attempts != 1 || !st.NextInFuture {
		t.Fatalf("the retry was not scheduled: %+v", st)
	}
	r.RelayOnce(context.Background())
	outbox.NewRelay(pool, pub, time.Second, 10, zap.NewNop()).RelayOnce(context.Background()) // a restarted process
	if len(pub.calls) != 1 {
		t.Fatalf("the broker was called %d times before the retry was due, want 1", len(pub.calls))
	}
}

// A claim held by a relay that died expires and another relay takes the row over; a live claim is respected.
func TestDurableRelay_LeaseExpiryRecoversACrashedRelaysClaim(t *testing.T) {
	pool := openTestPool(t)
	id := seedOutbox(t, pool, "c-1", "contract.created")
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET lease_owner = 'dead-relay', lease_until = now() + interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	up := &scriptPub{fn: func(string) error { return nil }}
	r := outbox.NewRelay(pool, up, time.Second, 10, zap.NewNop())
	if n := r.RelayOnce(context.Background()); n != 0 || len(up.calls) != 0 {
		t.Fatalf("a live lease was taken over: %d %v", n, up.calls)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET lease_until = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if n := r.RelayOnce(context.Background()); n != 1 || len(up.calls) != 1 || up.calls[0] != id {
		t.Fatalf("an expired lease was not recovered: %d %v", n, up.calls)
	}
	if st := stateOf(t, pool, id); !st.Published || st.LeaseOwner != nil {
		t.Fatalf("after takeover: %+v", st)
	}
}

// Two relays polling at once never deliver the same row twice.
func TestDurableRelay_TwoRelaysDoNotDeliverTheSameRowTwice(t *testing.T) {
	pool := openTestPool(t)
	for i := 0; i < 12; i++ {
		seedOutbox(t, pool, "c-"+string(rune('a'+i)), "contract.created")
	}
	seen := make(chan string, 64)
	mk := func() *outbox.Relay {
		return outbox.NewRelay(pool, &chanPub{seen}, time.Second, 4, zap.NewNop())
	}
	a, b := mk(), mk()
	done := make(chan struct{}, 2)
	for _, r := range []*outbox.Relay{a, b} {
		go func(r *outbox.Relay) {
			for i := 0; i < 6; i++ {
				r.RelayOnce(context.Background())
			}
			done <- struct{}{}
		}(r)
	}
	<-done
	<-done
	close(seen)
	got := map[string]int{}
	for id := range seen {
		got[id]++
	}
	if len(got) != 12 {
		t.Fatalf("delivered %d distinct rows, want 12", len(got))
	}
	for id, n := range got {
		if n != 1 {
			t.Fatalf("row %s delivered %d times", id, n)
		}
	}
}

type chanPub struct{ c chan string }

func (p *chanPub) PublishOutbox(_ context.Context, id, _ string, _ []byte) error {
	p.c <- id
	return nil
}

// A permanent failure is quarantined at once and never polled again; only a redrive makes it eligible.
func TestDurableRelay_APermanentFailureIsQuarantinedNotRetried(t *testing.T) {
	pool := openTestPool(t)
	id := seedOutbox(t, pool, "c-1", "contract.created")
	pub := &scriptPub{fn: func(string) error { return outbox.Permanent(errors.New("message too large")) }}
	r := outbox.NewRelay(pool, pub, time.Second, 10, zap.NewNop())
	r.RelayOnce(context.Background())
	st := stateOf(t, pool, id)
	if !st.Quarantined || st.Reason == nil || *st.Reason != "PERMANENT_DELIVERY_ERROR" || st.Class == nil || *st.Class != "PERMANENT" || st.Published {
		t.Fatalf("not quarantined: %+v", st)
	}
	makeDue(t, pool)
	r.RelayOnce(context.Background())
	if len(pub.calls) != 1 {
		t.Fatalf("a quarantined row was retried: %d calls", len(pub.calls))
	}
	if !outbox.IsPermanent(outbox.Permanent(errors.New("x"))) || outbox.IsPermanent(errors.New("x")) || outbox.Permanent(nil) != nil {
		t.Fatal("IsPermanent/Permanent")
	}
}

// Per-aggregate order: while an earlier event of an aggregate is undelivered, a later one is not sent, in the same
// batch or in a later one; other aggregates are not held up.
func TestDurableRelay_KeepsPerAggregateOrderWhileAnEarlierEventFails(t *testing.T) {
	pool := openTestPool(t)
	first := seedOutbox(t, pool, "c-1", "contract.created")
	second := seedOutbox(t, pool, "c-1", "contract.approved")
	other := seedOutbox(t, pool, "c-2", "contract.created")
	failFirst := true
	pub := &scriptPub{fn: func(id string) error {
		if id == first && failFirst {
			return errors.New("broker hiccup")
		}
		return nil
	}}
	r := outbox.NewRelay(pool, pub, time.Second, 10, zap.NewNop()).WithTripAfter(100)

	if n := r.RelayOnce(context.Background()); n != 1 {
		t.Fatalf("delivered %d, want only the other aggregate's event", n)
	}
	for _, id := range pub.calls {
		if id == second {
			t.Fatal("a later event was sent ahead of an undelivered earlier one")
		}
	}
	if st := stateOf(t, pool, second); st.Attempts != 0 || st.Published || st.LeaseOwner != nil {
		t.Fatalf("the held-back event was charged an attempt or kept its lease: %+v", st)
	}
	if !stateOf(t, pool, other).Published {
		t.Fatal("an unrelated aggregate was held up")
	}
	// the next poll: the first is not due yet, and the second stays behind it
	r.RelayOnce(context.Background())
	if stateOf(t, pool, second).Published {
		t.Fatal("the later event overtook the earlier one in a later batch")
	}
	failFirst = false
	makeDue(t, pool)
	r.RelayOnce(context.Background())
	makeDue(t, pool)
	r.RelayOnce(context.Background())
	if !stateOf(t, pool, first).Published || !stateOf(t, pool, second).Published {
		t.Fatal("order was not restored once the broker recovered")
	}
	var order []string
	for _, id := range pub.calls {
		if id == first || id == second {
			order = append(order, id)
		}
	}
	if len(order) < 2 || order[len(order)-2] != first || order[len(order)-1] != second {
		t.Fatalf("delivery order %v, want first then second last", order)
	}
}

// Backpressure: after TripAfter consecutive failures the batch stops, the unsent claims are released untouched and
// the relay pauses instead of hammering a broker that is down.
func TestDurableRelay_ABrokerOutageTripsTheBreakerAndReleasesUnsentClaims(t *testing.T) {
	pool := openTestPool(t)
	var ids []string
	for i := 0; i < 8; i++ {
		ids = append(ids, seedOutbox(t, pool, "c-"+string(rune('a'+i)), "contract.created"))
	}
	pub := &scriptPub{fn: func(string) error { return errors.New("broker down") }}
	r := outbox.NewRelay(pool, pub, time.Minute, 8, zap.NewNop()).WithTripAfter(3)
	r.RelayOnce(context.Background())
	if len(pub.calls) != 3 {
		t.Fatalf("the batch made %d broker calls, want it to stop at 3", len(pub.calls))
	}
	untouched := 0
	for _, id := range ids {
		st := stateOf(t, pool, id)
		if st.LeaseOwner != nil {
			t.Fatalf("a claim was left held: %s", id)
		}
		if st.Attempts == 0 {
			untouched++
		}
	}
	if untouched != 5 {
		t.Fatalf("%d rows were charged no attempt, want the 5 that were never sent", untouched)
	}
	makeDue(t, pool)
	r.RelayOnce(context.Background())
	if len(pub.calls) != 3 {
		t.Fatalf("the relay polled while its breaker was open: %d calls", len(pub.calls))
	}
}

// The migration quarantines what the old cap had stranded (it does not make it eligible again), and re-running it is
// harmless.
func TestDurableOutboxMigration_QuarantinesRowsTheOldCapStrandedAndIsRepeatable(t *testing.T) {
	pool := openTestPool(t)
	stranded := seedOutbox(t, pool, "c-1", "contract.created")
	live := seedOutbox(t, pool, "c-2", "contract.created")
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET publish_attempts = 10, last_error = 'broker down' WHERE outbox_event_id::text = $1`, stranded); err != nil {
		t.Fatal(err)
	}
	for run := 0; run < 2; run++ {
		sql, err := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", "000031_durable_outbox_delivery.up.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(context.Background(), string(sql)); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}
	st := stateOf(t, pool, stranded)
	if !st.Quarantined || st.Reason == nil || *st.Reason != outbox.QuarantineLegacyStranded || st.Published {
		t.Fatalf("a stranded row was not quarantined: %+v", st)
	}
	if st := stateOf(t, pool, live); st.Quarantined {
		t.Fatalf("a healthy row was quarantined: %+v", st)
	}
	up := &scriptPub{fn: func(string) error { return nil }}
	outbox.NewRelay(pool, up, time.Second, 10, zap.NewNop()).RelayOnce(context.Background())
	for _, id := range up.calls {
		if id == stranded {
			t.Fatal("a stranded row was re-sent without a redrive")
		}
	}
}

func TestDurableRelay_InventoryCountsTheBacklog(t *testing.T) {
	pool := openTestPool(t)
	q := seedOutbox(t, pool, "c-1", "contract.created")
	behind := seedOutbox(t, pool, "c-1", "contract.approved")
	seedOutbox(t, pool, "c-2", "contract.created")
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET quarantined_at = now(), quarantine_reason = $2 WHERE outbox_event_id::text = $1`, q, outbox.QuarantineLegacyStranded); err != nil {
		t.Fatal(err)
	}
	inv, err := outbox.NewRelay(pool, &scriptPub{}, time.Second, 10, nil).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if inv.Pending != 3 || inv.Quarantined != 1 || inv.LegacyStranded != 1 || inv.BlockedBehindQuarantine != 1 || inv.Due != 2 ||
		inv.OldestPendingAgeSeconds == nil {
		t.Fatalf("inventory: %+v", inv)
	}
	_ = behind
}
