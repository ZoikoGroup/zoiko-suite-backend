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

	"zoiko.io/payment-run-svc/internal/domain"
	"zoiko.io/payment-run-svc/internal/middleware"
)

// Tracker ID-06 against a real, fully migrated database (migration 000009): CreateRunClaimed replays a retry with its
// instructions and payables, refuses a reused key with another request, survives concurrent first attempts, still
// refuses a new key over a used authorization, and scopes keys to the tenant.

func runIdemStore(t *testing.T) (*PgStore, *pgxpool.Pool) {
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

// runHash makes a full 64-character hash: request_hash is CHAR(64), so a shorter value would come back space-padded.
func runHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func runFixture(authID string) (domain.CreateRunRequest, []domain.RunInstruction) {
	return domain.CreateRunRequest{
			LegalEntityID: uuid.New().String(), PayingBankAccountRef: "acct", Currency: "USD",
			ValueDate: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), PaymentMethod: "ACH", AuthorizationIDs: []string{authID},
		}, []domain.RunInstruction{
			{AuthorizationID: authID, AuthorizationFingerprint: "fp", PayeeRef: "a", NetAmount: 150.25, NetAmountText: "150.25", Currency: "USD",
				Payables: []domain.InstructionPayable{
					{PayableSource: "AP_INVOICE", SourceReference: "inv-1", GrossAmount: 110, WithholdingAmount: 10, NetAmount: 100},
					{PayableSource: "AP_INVOICE", SourceReference: "inv-2", GrossAmount: 50.25, NetAmount: 50.25},
				}},
			{AuthorizationID: authID, AuthorizationFingerprint: "fp", PayeeRef: "b", NetAmount: 200, NetAmountText: "200.00", Currency: "USD",
				Payables: []domain.InstructionPayable{{PayableSource: "EXPENSE_CLAIM", SourceReference: "c-1", GrossAmount: 200, NetAmount: 200}}},
		}
}

func runCount(t *testing.T, pool *pgxpool.Pool, query, tenant string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, tenant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const (
	qRuns    = `SELECT count(*) FROM payment_runs WHERE tenant_id = $1`
	qCreated = `SELECT count(*) FROM run_events WHERE tenant_id = $1 AND event_type = 'PAYMENT_RUN_CREATED'`
	qOutbox  = `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type = 'PAYMENT_RUN_CREATED'`
)

func TestCreateRunClaimed_RetryReplaysRunInstructionsAndPayables(t *testing.T) {
	s, pool := runIdemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	req, ins := runFixture("auth-" + uuid.NewString())
	h := runHash("request-1")

	if _, _, found, err := s.ReplayCreateRun(ctx, tenant, "key-1", h); err != nil || found {
		t.Fatalf("unused key: found=%v err=%v", found, err)
	}
	run, created, replay, err := s.CreateRunClaimed(ctx, tenant, req, ins, "maker", "key-1", h)
	if err != nil || replay {
		t.Fatalf("first: replay=%v err=%v", replay, err)
	}
	for _, call := range []string{"ReplayCreateRun", "CreateRunClaimed"} {
		var again *domain.PaymentRun
		var got []domain.RunInstruction
		var ok bool
		if call == "ReplayCreateRun" {
			again, got, ok, err = s.ReplayCreateRun(ctx, tenant, "key-1", h)
		} else {
			again, got, ok, err = s.CreateRunClaimed(ctx, tenant, req, ins, "maker", "key-1", h)
		}
		if err != nil || !ok || again.RunID != run.RunID {
			t.Fatalf("%s: expected a replay of %s, got ok=%v err=%v run=%+v", call, run.RunID, ok, err, again)
		}
		if len(got) != len(created) {
			t.Fatalf("%s: %d instructions, first answer had %d", call, len(got), len(created))
		}
		byPayee := map[string]domain.RunInstruction{}
		for _, i := range got {
			byPayee[i.PayeeRef] = i
		}
		for _, c := range created {
			g := byPayee[c.PayeeRef]
			if g.InstructionID != c.InstructionID || len(g.Payables) != len(c.Payables) {
				t.Fatalf("%s: instruction for %s differs: got %+v, first %+v", call, c.PayeeRef, g, c)
			}
		}
	}
	if runCount(t, pool, qRuns, tenant) != 1 || runCount(t, pool, qCreated, tenant) != 1 || runCount(t, pool, qOutbox, tenant) != 1 {
		t.Fatalf("expected 1 run, 1 PAYMENT_RUN_CREATED event and 1 outbox row")
	}
}

func TestCreateRunClaimed_DifferentRequestConflicts(t *testing.T) {
	s, pool := runIdemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	req, ins := runFixture("auth-" + uuid.NewString())
	if _, _, _, err := s.CreateRunClaimed(ctx, tenant, req, ins, "maker", "key-1", runHash("r1")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.ReplayCreateRun(ctx, tenant, "key-1", runHash("r2")); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("ReplayCreateRun: expected ErrIdempotencyKeyConflict, got %v", err)
	}
	req2, ins2 := runFixture("auth-" + uuid.NewString())
	if _, _, _, err := s.CreateRunClaimed(ctx, tenant, req2, ins2, "maker", "key-1", runHash("r2")); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("CreateRunClaimed: expected ErrIdempotencyKeyConflict, got %v", err)
	}
	if n := runCount(t, pool, qRuns, tenant); n != 1 {
		t.Fatalf("a conflict created a run: %d runs", n)
	}
}

func TestCreateRunClaimed_ConcurrentFirstAttemptsCreateOne(t *testing.T) {
	s, pool := runIdemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	req, ins := runFixture("auth-" + uuid.NewString())
	h := runHash("race")

	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	ids, replays, errs := make([]string, n), make([]bool, n), make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			run, _, replay, err := s.CreateRunClaimed(ctx, tenant, req, ins, "maker", "race-key", h)
			errs[i], replays[i] = err, replay
			if run != nil {
				ids[i] = run.RunID
			}
		}(i)
	}
	close(start)
	wg.Wait()
	created := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("attempt %d: err=%v run=%s, attempt 0 run=%s", i, errs[i], ids[i], ids[0])
		}
		if !replays[i] {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("expected exactly 1 attempt to create, got %d", created)
	}
	if runCount(t, pool, qRuns, tenant) != 1 || runCount(t, pool, qCreated, tenant) != 1 || runCount(t, pool, qOutbox, tenant) != 1 {
		t.Fatalf("a losing attempt left an orphan run, event or outbox row")
	}
}

func TestCreateRunClaimed_NewKeyForAUsedAuthorizationIsRefused(t *testing.T) {
	s, pool := runIdemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	req, ins := runFixture("auth-" + uuid.NewString())
	if _, _, _, err := s.CreateRunClaimed(ctx, tenant, req, ins, "maker", "key-1", runHash("r")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.CreateRunClaimed(ctx, tenant, req, ins, "maker", "key-2", runHash("r")); !errors.Is(err, domain.ErrAuthorizationNotEligible) {
		t.Fatalf("expected ErrAuthorizationNotEligible, got %v", err)
	}
	if n := runCount(t, pool, `SELECT count(*) FROM command_idempotency WHERE tenant_id = $1`, tenant); n != 1 {
		t.Fatalf("the refused attempt left a claim: %d claims", n)
	}
}

func TestCreateRunClaimed_KeyScopedToTenant(t *testing.T) {
	s, _ := runIdemStore(t)
	t1, t2 := uuid.New().String(), uuid.New().String()
	req1, ins1 := runFixture("auth-" + uuid.NewString())
	req2, ins2 := runFixture("auth-" + uuid.NewString())
	h := runHash("same")
	a, _, _, err := s.CreateRunClaimed(middleware.WithTenant(context.Background(), t1), t1, req1, ins1, "maker", "shared-key", h)
	if err != nil {
		t.Fatal(err)
	}
	b, _, replay, err := s.CreateRunClaimed(middleware.WithTenant(context.Background(), t2), t2, req2, ins2, "maker", "shared-key", h)
	if err != nil || replay || a.RunID == b.RunID {
		t.Fatalf("tenant 2's first use must create its own run: replay=%v err=%v", replay, err)
	}
}

func TestCreateRunClaimed_RejectsMissingInputs(t *testing.T) {
	s, _ := runIdemStore(t)
	tenant := uuid.New().String()
	req, ins := runFixture("auth-" + uuid.NewString())
	ctx := middleware.WithTenant(context.Background(), tenant)
	if _, _, _, err := s.CreateRunClaimed(ctx, tenant, req, ins, "maker", "", runHash("x")); !errors.Is(err, domain.ErrIdempotencyKeyRequired) {
		t.Fatalf("empty key: got %v", err)
	}
	if _, _, _, err := s.CreateRunClaimed(context.Background(), "", req, ins, "maker", "k", runHash("x")); !errors.Is(err, domain.ErrTenantRequired) {
		t.Fatalf("empty tenant: got %v", err)
	}
	if _, _, _, err := s.ReplayCreateRun(context.Background(), "", "k", runHash("x")); !errors.Is(err, domain.ErrTenantRequired) {
		t.Fatalf("empty tenant replay: got %v", err)
	}
	bad := "not-a-uuid"
	if _, _, _, err := s.ReplayCreateRun(middleware.WithTenant(context.Background(), bad), bad, "k", runHash("x")); !errors.Is(err, domain.ErrTenantRequired) {
		t.Fatalf("non-UUID tenant: got %v", err)
	}
}

func TestRunCommandIdempotency_AppendOnly(t *testing.T) {
	s, pool := runIdemStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	req, ins := runFixture("auth-" + uuid.NewString())
	if _, _, _, err := s.CreateRunClaimed(ctx, tenant, req, ins, "maker", "key-1", runHash("r")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE command_idempotency SET request_hash = $2 WHERE tenant_id = $1`, tenant, runHash("forged")); err == nil {
		t.Fatalf("a claim's request hash was rewritten")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM command_idempotency WHERE tenant_id = $1`, tenant); err == nil {
		t.Fatalf("a claim was deleted")
	}
}
