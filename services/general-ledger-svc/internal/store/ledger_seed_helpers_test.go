package store_test

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// sqlStmt is one statement of a fixture transaction.
type sqlStmt struct {
	sql  string
	args []any
}

// execInTx runs the statements in one transaction. A fixture that writes ledger rows directly writes a whole journal
// this way, as appendLedgerEntries does: the ledger's journal-balance check (migration 000038, DEFERRABLE INITIALLY
// DEFERRED) runs at commit, once all of the journal's lines exist.
func execInTx(ctx context.Context, pool *pgxpool.Pool, stmts ...sqlStmt) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, s := range stmts {
		if _, err := tx.Exec(ctx, s.sql, s.args...); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// execLegacyLedger writes rows the way a feed could before migration 000038, bypassing the journal-balance check:
// session_replication_role = replica suspends ordinary triggers for this transaction only, and needs a superuser
// (the test admin pool). Only for tests proving that legacy imbalanced data stays visible, never for anything a
// service does.
func execLegacyLedger(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) error {
	return execInTx(ctx, pool, sqlStmt{`SET LOCAL session_replication_role = replica`, nil}, sqlStmt{sql, args})
}
