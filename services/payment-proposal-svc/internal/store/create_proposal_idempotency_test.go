package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/payment-proposal-svc/internal/domain"
	"zoiko.io/payment-proposal-svc/internal/middleware"
)

// Tracker ID-05 against a real, fully migrated database (migration 000005): CreateProposalClaimed replays a retry, rejects a
// reused key with a different request, survives concurrent first attempts, and scopes keys to the tenant.

func idemStore(t *testing.T) (*PgStore, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Skipping Postgres integration test: TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return NewPgStore(pool, zap.NewNop()), pool
}

// hash64 makes a full 64-character hash: request_hash is CHAR(64), so a shorter value would come back space-padded.
func hash64(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func idemReq() domain.CreateProposalRequest {
	return domain.CreateProposalRequest{
		LegalEntityID: uuid.New().String(), PayingBankAccountRef: "acct-1", Currency: "USD",
		PaymentDate: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), PaymentMethod: "ACH",
	}
}

// countFor counts a tenant's rows with an explicit tenant filter (the test connects as a superuser, which bypasses RLS).
func countFor(t *testing.T, pool *pgxpool.Pool, table, tenant string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table+` WHERE tenant_id = $1`, tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreateProposalClaimed_RetryReplays(t *testing.T) {
	s, pool := idemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	req, h := idemReq(), hash64("request-1")

	first, replay, err := s.CreateProposalClaimed(ctx, tenant, req, "maker", "key-1", h)
	if err != nil || replay {
		t.Fatalf("first attempt: replay=%v err=%v", replay, err)
	}
	again, replay, err := s.CreateProposalClaimed(ctx, tenant, req, "maker", "key-1", h)
	if err != nil || !replay {
		t.Fatalf("retry: expected a replay, got replay=%v err=%v", replay, err)
	}
	if again.ProposalID != first.ProposalID || again.Status != domain.StatusDraft {
		t.Fatalf("retry returned %+v, want the first proposal %s", again, first.ProposalID)
	}
	if n := countFor(t, pool, "payment_proposals", tenant); n != 1 {
		t.Fatalf("expected 1 proposal, got %d", n)
	}
	if n := countFor(t, pool, "proposal_events", tenant); n != 1 {
		t.Fatalf("expected 1 created event, got %d", n)
	}
	if n := countFor(t, pool, "command_idempotency", tenant); n != 1 {
		t.Fatalf("expected 1 claim, got %d", n)
	}
}

func TestCreateProposalClaimed_DifferentRequestConflicts(t *testing.T) {
	s, pool := idemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)

	if _, _, err := s.CreateProposalClaimed(ctx, tenant, idemReq(), "maker", "key-1", hash64("request-1")); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.CreateProposalClaimed(ctx, tenant, idemReq(), "maker", "key-1", hash64("request-2"))
	if !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("expected ErrIdempotencyKeyConflict, got %v", err)
	}
	if n := countFor(t, pool, "payment_proposals", tenant); n != 1 {
		t.Fatalf("a conflict must not create a proposal: got %d", n)
	}
}

func TestCreateProposalClaimed_ConcurrentFirstAttemptsCreateOne(t *testing.T) {
	s, pool := idemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	req, h := idemReq(), hash64("request-race")

	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	ids, replays, errs := make([]string, n), make([]bool, n), make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			p, replay, err := s.CreateProposalClaimed(ctx, tenant, req, "maker", "race-key", h)
			errs[i], replays[i] = err, replay
			if p != nil {
				ids[i] = p.ProposalID
			}
		}(i)
	}
	close(start)
	wg.Wait()

	created := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("attempt %d failed: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("attempt %d got proposal %s, attempt 0 got %s", i, ids[i], ids[0])
		}
		if !replays[i] {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("expected exactly 1 attempt to create, got %d", created)
	}
	if got := countFor(t, pool, "payment_proposals", tenant); got != 1 {
		t.Fatalf("expected 1 proposal after %d concurrent attempts, got %d", n, got)
	}
	if got := countFor(t, pool, "proposal_events", tenant); got != 1 {
		t.Fatalf("a losing attempt left an orphan event: %d events", got)
	}
}

func TestCreateProposalClaimed_KeyScopedToTenant(t *testing.T) {
	s, _ := idemStore(t)
	t1, t2 := uuid.New().String(), uuid.New().String()
	h := hash64("same-request")
	a, _, err := s.CreateProposalClaimed(middleware.WithTenant(context.Background(), t1), t1, idemReq(), "maker", "shared-key", h)
	if err != nil {
		t.Fatal(err)
	}
	b, replay, err := s.CreateProposalClaimed(middleware.WithTenant(context.Background(), t2), t2, idemReq(), "maker", "shared-key", h)
	if err != nil || replay {
		t.Fatalf("tenant 2 first use: replay=%v err=%v", replay, err)
	}
	if a.ProposalID == b.ProposalID {
		t.Fatalf("tenant 2 was handed tenant 1's proposal")
	}
}

func TestCreateProposalClaimed_RejectsMissingInputs(t *testing.T) {
	s, _ := idemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	if _, _, err := s.CreateProposalClaimed(ctx, tenant, idemReq(), "maker", "", hash64("x")); !errors.Is(err, domain.ErrIdempotencyKeyRequired) {
		t.Fatalf("empty key: expected ErrIdempotencyKeyRequired, got %v", err)
	}
	if _, _, err := s.CreateProposalClaimed(context.Background(), "", idemReq(), "maker", "k", hash64("x")); !errors.Is(err, domain.ErrTenantRequired) {
		t.Fatalf("empty tenant: expected ErrTenantRequired, got %v", err)
	}
	bad := "not-a-uuid"
	if _, _, err := s.CreateProposalClaimed(middleware.WithTenant(context.Background(), bad), bad, idemReq(), "maker", "k", hash64("x")); !errors.Is(err, domain.ErrTenantRequired) {
		t.Fatalf("non-UUID tenant: expected ErrTenantRequired, got %v", err)
	}
}

func TestCommandIdempotency_AppendOnly(t *testing.T) {
	s, pool := idemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	if _, _, err := s.CreateProposalClaimed(ctx, tenant, idemReq(), "maker", "key-1", hash64("r")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE command_idempotency SET request_hash = $2 WHERE tenant_id = $1`, tenant, hash64("forged")); err == nil {
		t.Fatalf("a claim's request hash was rewritten")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM command_idempotency WHERE tenant_id = $1`, tenant); err == nil {
		t.Fatalf("a claim was deleted")
	}
}
