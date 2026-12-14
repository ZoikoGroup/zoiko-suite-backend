package store_test

// ACC-05 negative path "cross-book query leakage": a ledger query scoped to one book of an entity returns none of the
// entity's other books, and no entry of another entity under any book.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/domain"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
	"zoiko.io/general-ledger-svc/internal/store"
)

func TestQueryLedger_BookScopeLeaksNoOtherBook_RealDB(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"))
	ctx := context.Background()
	tenant, entity, other := uuid.NewString(), uuid.NewString(), uuid.NewString()

	post := func(ent, book, account string) {
		t.Helper()
		j := uuid.NewString()
		line := func(n int, acct, dr, cr string) sqlStmt {
			return sqlStmt{`INSERT INTO ledger_entries (ledger_entry_id, tenant_id, legal_entity_id, book_id, fiscal_period, journal_id, journal_line_id,
					line_number, account_code, debit_amount, credit_amount, currency_code, transaction_date, posting_date, correlation_id, created_at)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4, '2026-09', $5::uuid, $6::uuid, $7, $8, $9::numeric, $10::numeric, 'GBP', '2026-09-01', '2026-09-01', 'c', now())`,
				[]any{uuid.NewString(), tenant, ent, book, j, uuid.NewString(), n, acct, dr, cr}}
		}
		if err := execInTx(ctx, pool, line(1, account, "10.00", "0.00"), line(2, "9000", "0.00", "10.00")); err != nil {
			t.Fatal(err)
		}
	}
	post(entity, "STAT", "1000")
	post(entity, "MGMT", "1100")
	post(other, "STAT", "1200")

	tctx := svcmiddleware.WithTenant(ctx, tenant)
	query := func(book string) []domain.LedgerEntry {
		t.Helper()
		got, _, err := s.QueryLedger(tctx, tenant, domain.QueryLedgerFilter{LegalEntityID: entity, BookID: book}, 100)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, e := range query("STAT") {
		if e.BookID != "STAT" || e.LegalEntityID != entity {
			t.Fatalf("a STAT query returned %s/%s", e.LegalEntityID, e.BookID)
		}
	}
	if n := len(query("STAT")); n != 2 {
		t.Fatalf("the STAT book of the entity has 2 entries, got %d", n)
	}
	for _, e := range query("MGMT") {
		if e.BookID != "MGMT" {
			t.Fatalf("an MGMT query returned book %s", e.BookID)
		}
	}
	if n := len(query("TAX")); n != 0 {
		t.Fatalf("a book with no entries returns none, got %d", n)
	}
	if n := len(query("")); n != 4 {
		t.Fatalf("the unscoped query is still the entity only: want 4, got %d", n)
	}
}
