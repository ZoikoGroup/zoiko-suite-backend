package store_test

// Tracker ID-15 (migration 000042): a create request records its hash with the journal, and a repeat of its correlation_id is
// answered with that journal only when it is the same request. Real Postgres through the test pool, a superuser connection on
// which RLS does not apply: only the explicit tenant filter keeps tenants apart.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/domain"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
	"zoiko.io/general-ledger-svc/internal/store"
)

type hashFixture struct {
	pool   *pgxpool.Pool
	s      *store.PgStore
	tenant string
	entity string
	ctx    context.Context
}

func newHashFixture(t *testing.T) *hashFixture {
	pool := openTestPool(t)
	tenant := uuid.NewString()
	return &hashFixture{pool: pool, s: store.New(pool, zap.NewNop(), store.WithEventRegion("uk")), tenant: tenant, entity: uuid.NewString(),
		ctx: svcmiddleware.WithTenant(context.Background(), tenant)}
}

// create writes a journal under correlation with the given request hash ("" records none, as every other path does).
func (f *hashFixture) create(t *testing.T, tenant, correlation, hash string, shape func(*domain.JournalHeader)) (*domain.JournalHeader, bool, error) {
	t.Helper()
	h := &domain.JournalHeader{
		JournalID: uuid.NewString(), TenantID: tenant, LegalEntityID: f.entity, FiscalPeriod: "2026-10", Status: domain.JournalStatusPending,
		JournalType: domain.JournalTypeStandard, TransactionDate: domain.NewDate(2026, 10, 30), PostingDate: domain.NewDate(2026, 10, 30),
		CurrencyCode: "GBP", CreatedByPrincipalID: "preparer-1", CorrelationID: correlation, ApprovalStatus: domain.ApprovalStatusDraft,
	}
	if hash != "" {
		h.RequestHash = &hash
	}
	if shape != nil {
		shape(h)
	}
	lines := []domain.JournalLine{
		{AccountCode: "6100", DebitAmount: domain.MustAmount("100")},
		{AccountCode: "2100", CreditAmount: domain.MustAmount("100")},
	}
	ctx := f.ctx
	if tenant != f.tenant {
		ctx = svcmiddleware.WithTenant(context.Background(), tenant)
	}
	_, created, err := f.s.CreateJournal(ctx, h, lines)
	return h, created, err
}

func (f *hashFixture) journalsUnder(t *testing.T, correlation string) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM journal_headers WHERE tenant_id = $1 AND correlation_id = $2`,
		f.tenant, correlation).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestJournalRequestHash_IsRecordedAndReadBack(t *testing.T) {
	f := newHashFixture(t)
	h, created, err := f.create(t, f.tenant, "c-1", hex64("a"), nil)
	if err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	got, _, err := f.s.GetJournalByCorrelationID(f.ctx, f.tenant, "c-1")
	if err != nil || got == nil || got.JournalID != h.JournalID || got.RequestHash == nil || *got.RequestHash != hex64("a") {
		t.Fatalf("the hash survives a round trip: %+v %v", got, err)
	}
}

func TestJournalRequestHash_TheSameRequestReplaysAndAnotherIsRefused(t *testing.T) {
	f := newHashFixture(t)
	hashA, hashB := hex64("a"), hex64("b")
	first, _, err := f.create(t, f.tenant, "c-1", hashA, nil)
	if err != nil {
		t.Fatal(err)
	}
	again, created, err := f.create(t, f.tenant, "c-1", hashA, nil)
	if err != nil || created || again.JournalID != first.JournalID {
		t.Fatalf("the same request replays: %v %v %s", created, err, again.JournalID)
	}
	if _, _, err := f.create(t, f.tenant, "c-1", hashB, nil); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("another request is refused: %v", err)
	}
	if f.journalsUnder(t, "c-1") != 1 {
		t.Fatal("one journal")
	}
	// the other paths record no hash and keep their own replay: a reversal or posting resolving its correlation_id is unchanged
	if h, created, err := f.create(t, f.tenant, "c-1", "", nil); err != nil || created || h.JournalID != first.JournalID {
		t.Fatalf("a path that records no hash still replays: %v %v", created, err)
	}
}

func TestJournalRequestHash_AJournalWithoutAHash(t *testing.T) {
	f := newHashFixture(t)
	if _, _, err := f.create(t, f.tenant, "legacy", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, created, err := f.create(t, f.tenant, "legacy", hex64("a"), nil); err != nil || created {
		t.Fatalf("a plain create from before the migration replays as it always did: %v %v", created, err)
	}
	src := uuid.NewString()
	if _, _, err := f.create(t, f.tenant, "posted", "", func(h *domain.JournalHeader) { h.SourceEventID = &src }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.create(t, f.tenant, "posted", hex64("a"), nil); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("an event posting is never a create request's journal: %v", err)
	}
}

func TestJournalRequestHash_ConcurrentRequestsUnderOneCorrelation(t *testing.T) {
	f := newHashFixture(t)
	const n = 8
	hashes := []string{hex64("a"), hex64("b")}
	type result struct {
		id      string
		hash    string
		created bool
		err     error
	}
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hash := hashes[i%2]
			h, created, err := f.create(t, f.tenant, "race", hash, nil)
			results[i] = result{h.JournalID, hash, created, err}
		}()
	}
	wg.Wait()
	var winner result
	for _, r := range results {
		if r.created {
			if winner.created {
				t.Fatal("two requests created a journal")
			}
			winner = r
		}
	}
	if !winner.created {
		t.Fatalf("one request creates: %+v", results)
	}
	for i, r := range results {
		switch {
		case r.created:
		case r.hash == winner.hash:
			if r.err != nil || r.id != winner.id {
				t.Fatalf("request %d, the same request, replays the winner: %+v", i, r)
			}
		default:
			if !errors.Is(r.err, domain.ErrIdempotencyKeyConflict) {
				t.Fatalf("request %d, another request, is refused: %+v", i, r)
			}
		}
	}
	if f.journalsUnder(t, "race") != 1 {
		t.Fatal("one journal")
	}
}

func TestJournalRequestHash_AnotherTenantsCorrelationIsItsOwn(t *testing.T) {
	f := newHashFixture(t)
	if _, _, err := f.create(t, f.tenant, "shared", hex64("a"), nil); err != nil {
		t.Fatal(err)
	}
	other := uuid.NewString()
	h, created, err := f.create(t, other, "shared", hex64("b"), nil)
	if err != nil || !created {
		t.Fatalf("tenant %s creates under its own correlation_id: %v %v", other, created, err)
	}
	got, _, err := f.s.GetJournalByCorrelationID(svcmiddleware.WithTenant(context.Background(), other), other, "shared")
	if err != nil || got == nil || got.JournalID != h.JournalID {
		t.Fatalf("each tenant reads its own: %+v %v", got, err)
	}
}

func hex64(c string) string {
	out := ""
	for range 64 {
		out += c
	}
	return out
}
