package store_test

// Migration 000038: the database holds ZS-DATA-001 §11's ledger integrity constraint for every writer: a journal in
// ledger_entries has at least two lines with an amount and balances per currency when its transaction commits; a
// line is non-negative and one-sided.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestLedgerJournalBalance_HeldByTheDatabase_RealDB(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	tenant, entity := uuid.NewString(), uuid.NewString()

	line := func(journal string, n int, account, debit, credit, ccy string) sqlStmt {
		return sqlStmt{`INSERT INTO ledger_entries (ledger_entry_id, tenant_id, legal_entity_id, book_id, fiscal_period, journal_id, journal_line_id,
				line_number, account_code, debit_amount, credit_amount, currency_code, transaction_date, posting_date, correlation_id, created_at)
			VALUES ($1::uuid, $2::uuid, $3::uuid, '', '2026-09', $4::uuid, $5::uuid, $6, $7, $8::numeric, $9::numeric, $10, '2026-09-01', '2026-09-01', 'c', now())`,
			[]any{uuid.NewString(), tenant, entity, journal, uuid.NewString(), n, account, debit, credit, ccy}}
	}
	refused := func(name, want string, stmts ...sqlStmt) {
		t.Helper()
		err := execInTx(ctx, pool, stmts...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: want an error containing %q, got %v", name, want, err)
		}
	}

	j := uuid.NewString()
	if err := execInTx(ctx, pool, line(j, 1, "1200", "100.10", "0", "USD"), line(j, 2, "4000", "0", "60.05", "USD"), line(j, 3, "4100", "0", "40.05", "USD")); err != nil {
		t.Fatalf("a balanced journal is accepted: %v", err)
	}
	k := uuid.NewString()
	if err := execInTx(ctx, pool, line(k, 1, "1200", "1.125", "0", "KWD"), line(k, 2, "4000", "0", "1.125", "KWD"), line(k, 3, "1200", "4", "0", "EUR"), line(k, 4, "4000", "0", "4", "EUR")); err != nil {
		t.Fatalf("a journal balanced in each currency is accepted: %v", err)
	}

	u := uuid.NewString()
	refused("unbalanced", "does not balance", line(u, 1, "1200", "100.00", "0", "USD"), line(u, 2, "4000", "0", "99.99", "USD"))
	o := uuid.NewString()
	refused("one line", "at least two", line(o, 1, "1200", "5", "0", "USD"))
	m := uuid.NewString()
	refused("balanced only across currencies", "does not balance", line(m, 1, "1200", "10", "0", "USD"), line(m, 2, "4000", "0", "10", "EUR"))
	b := uuid.NewString()
	refused("a two-sided line", "ledger_entries_line_shape", line(b, 1, "1200", "5", "5", "USD"), line(b, 2, "4000", "0", "0", "USD"))
	n := uuid.NewString()
	refused("a negative amount", "ledger_entries_line_shape", line(n, 1, "1200", "-5", "0", "USD"), line(n, 2, "4000", "0", "-5", "USD"))

	// A line added to a journal after it was checked (SET CONSTRAINTS ... IMMEDIATE) is checked again.
	l := uuid.NewString()
	refused("a line after an immediate check", "does not balance",
		line(l, 1, "1200", "10", "0", "USD"), line(l, 2, "4000", "0", "10", "USD"),
		sqlStmt{`SET CONSTRAINTS ledger_journal_balanced IMMEDIATE`, nil},
		line(l, 3, "1200", "1", "0", "USD"))

	// A later transaction cannot unbalance a journal already in the ledger.
	refused("appending to a posted journal", "does not balance", line(j, 9, "1200", "0.01", "0", "USD"))

	// Nothing of the refused journals reached the ledger.
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ledger_entries WHERE journal_id = ANY($1::uuid[])`, []string{u, o, m, b, n, l}).Scan(&count); err != nil || count != 0 {
		t.Fatalf("refused journals left %d rows (%v)", count, err)
	}
}
