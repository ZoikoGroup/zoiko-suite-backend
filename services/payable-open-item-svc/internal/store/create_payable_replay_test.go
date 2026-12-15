package store

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/payable-open-item-svc/internal/domain"
	"zoiko.io/payable-open-item-svc/internal/middleware"
)

// Tracker ID-06 against a real, fully migrated database.

func replayStore(t *testing.T) (*PgStore, *pgxpool.Pool) {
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

func payableReq(ref string) domain.CreatePayableRequest {
	return domain.CreatePayableRequest{
		LegalEntityID: uuid.New().String(), SourceType: domain.SourceSupplierInvoice, SourceReference: ref,
		PayeeRef: "vendor-1", OriginalAmount: 125.5, Currency: "USD",
		// Nanoseconds on purpose: Postgres keeps microseconds, and the replay must still match.
		DueDate: time.Date(2026, 12, 31, 10, 30, 0, 123456789, time.UTC),
	}
}

func payableCount(t *testing.T, pool *pgxpool.Pool, tenant, ref string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM payable_open_items WHERE tenant_id = $1 AND source_reference = $2`,
		tenant, ref).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreatePayable_RepeatReturnsTheExistingPayable(t *testing.T) {
	s, pool := replayStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	ref := "INV-" + uuid.NewString()
	req := payableReq(ref)

	first, existing, err := s.CreatePayable(ctx, tenant, req, "p")
	if err != nil || existing {
		t.Fatalf("first: existing=%v err=%v", existing, err)
	}
	again, existing, err := s.CreatePayable(ctx, tenant, req, "p")
	if err != nil || !existing || again.PayableID != first.PayableID {
		t.Fatalf("repeat: existing=%v err=%v id=%v want %s", existing, err, again, first.PayableID)
	}
	if !again.MatchesCreate(req) {
		t.Fatalf("the stored payable must match the request that created it (cent amount, microsecond due date): %+v", again)
	}
	if n := payableCount(t, pool, tenant, ref); n != 1 {
		t.Fatalf("expected 1 payable, got %d", n)
	}
}

func TestCreatePayable_ConcurrentFirstAttemptsRecordOne(t *testing.T) {
	s, pool := replayStore(t)
	tenant := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenant)
	ref := "INV-" + uuid.NewString()
	req := payableReq(ref)

	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	ids, existings, errs := make([]string, n), make([]bool, n), make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			p, existing, err := s.CreatePayable(ctx, tenant, req, "p")
			errs[i], existings[i] = err, existing
			if p != nil {
				ids[i] = p.PayableID
			}
		}(i)
	}
	close(start)
	wg.Wait()
	created := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("attempt %d: err=%v id=%s, attempt 0 id=%s", i, errs[i], ids[i], ids[0])
		}
		if !existings[i] {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("expected exactly 1 attempt to create, got %d", created)
	}
	if got := payableCount(t, pool, tenant, ref); got != 1 {
		t.Fatalf("expected 1 payable, got %d", got)
	}
}

// FindBySource used to filter by source only. The runtime connects as a superuser, so RLS did not stop it returning
// another tenant's payable for the same invoice number.
func TestFindBySource_NeverReturnsAnotherTenantsPayable(t *testing.T) {
	s, _ := replayStore(t)
	tA, tB, tC := uuid.New().String(), uuid.New().String(), uuid.New().String()
	ref := "INV-" + uuid.NewString()
	a, _, err := s.CreatePayable(middleware.WithTenant(context.Background(), tA), tA, payableReq(ref), "p")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.CreatePayable(middleware.WithTenant(context.Background(), tB), tB, payableReq(ref), "p")
	if err != nil {
		t.Fatal(err)
	}
	// A repeat in tenant B is answered with B's payable, not A's under the same invoice number.
	if again, existing, err := s.CreatePayable(middleware.WithTenant(context.Background(), tB), tB, payableReq(ref), "p"); err != nil || !existing || again.PayableID != b.PayableID {
		t.Fatalf("tenant B repeat: existing=%v err=%v got %+v, want %s", existing, err, again, b.PayableID)
	}
	gotB, err := s.FindBySource(middleware.WithTenant(context.Background(), tB), domain.SourceSupplierInvoice, ref)
	if err != nil || gotB.PayableID != b.PayableID {
		t.Fatalf("tenant B must get its own payable %s, got %+v err=%v (tenant A's is %s)", b.PayableID, gotB, err, a.PayableID)
	}
	if _, err := s.FindBySource(middleware.WithTenant(context.Background(), tC), domain.SourceSupplierInvoice, ref); !errors.Is(err, domain.ErrPayableNotFound) {
		t.Fatalf("tenant C has no payable for %s: expected not found, got %v", ref, err)
	}
}

func TestCreatePayable_RequiresAUUIDTenant(t *testing.T) {
	s, _ := replayStore(t)
	if _, _, err := s.CreatePayable(context.Background(), "", payableReq("INV-x"), "p"); !errors.Is(err, domain.ErrTenantRequired) {
		t.Fatalf("empty tenant: expected ErrTenantRequired, got %v", err)
	}
	bad := "not-a-uuid"
	if _, _, err := s.CreatePayable(middleware.WithTenant(context.Background(), bad), bad, payableReq("INV-x"), "p"); !errors.Is(err, domain.ErrTenantRequired) {
		t.Fatalf("non-UUID tenant: expected ErrTenantRequired, got %v", err)
	}
}
