package store_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/store"
)

func TestConsumeCallbackNonce_ReplayExpiryAndTenantScope(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctxA, ctxB := tenantCtx("tenant-a"), tenantCtx("tenant-b")
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ttl := 15 * time.Minute
	const nonce = "nonce-0123456789abcdef"

	consume := func(ctx context.Context, key, n string, at time.Time) bool {
		t.Helper()
		ok, err := s.ConsumeCallbackNonce(ctx, key, n, at, at.Add(ttl))
		if err != nil {
			t.Fatalf("consume: %v", err)
		}
		return ok
	}
	if !consume(ctxA, "k1", nonce, now) {
		t.Fatal("first use must be fresh")
	}
	if consume(ctxA, "k1", nonce, now.Add(time.Minute)) {
		t.Fatal("a repeat inside the ttl must be refused")
	}
	if consume(ctxA, "k1", nonce, now.Add(ttl-time.Second)) {
		t.Fatal("a repeat just before expiry must be refused")
	}
	// same nonce under another key, and under another tenant, is a different triple
	if !consume(ctxA, "k2", nonce, now) {
		t.Fatal("same nonce under another key id must be fresh")
	}
	if !consume(ctxB, "k1", nonce, now) {
		t.Fatal("same nonce for another tenant must be fresh")
	}
	// after expiry the row is re-claimable (and was prunable)
	if !consume(ctxA, "k1", nonce, now.Add(ttl+time.Second)) {
		t.Fatal("a nonce past its expiry must be usable again")
	}
	if consume(ctxA, "k1", nonce, now.Add(ttl+2*time.Second)) {
		t.Fatal("the re-claimed nonce is single use again")
	}
	// pruning: an expired row of the tenant is deleted by the next callback of that tenant
	if !consume(ctxA, "k3", "nonce-prune-0123456789", now) {
		t.Fatal("fresh")
	}
	consume(ctxA, "k3", "nonce-other-0123456789", now.Add(2*ttl))
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM registry_callback_nonces WHERE tenant_id='tenant-a' AND key_id='k3' AND nonce='nonce-prune-0123456789'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expired nonce not pruned: %d %v", n, err)
	}
	// a missing tenant is refused, never stored
	if _, err := s.ConsumeCallbackNonce(context.Background(), "k1", nonce, now, now.Add(ttl)); err == nil {
		t.Fatal("no tenant in context must be an error")
	}
	_ = middleware.GetTenantID
}

func TestConsumeCallbackNonce_ConcurrentRacersOnlyOneWins(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var wins int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := s.ConsumeCallbackNonce(ctx, "k1", "nonce-race-0123456789", now, now.Add(15*time.Minute))
			if err != nil {
				t.Errorf("consume: %v", err)
			}
			if ok {
				atomic.AddInt32(&wins, 1)
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d concurrent callers consumed the same nonce, want exactly 1", wins)
	}
}
