//go:build integration

package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMigration000010Down runs 000010's own down (and up) files inside transactions that are rolled
// back, so the shared test database is left as it was.
func TestMigration000010Down(t *testing.T) {
	ctx := context.Background()
	downSQL := readMigrationFile(t, "000010_statement_evidence.down.sql")
	upSQL := readMigrationFile(t, "000010_statement_evidence.up.sql")

	// Statement evidence exists: the down refuses rather than forget it.
	f := newStmtFixture(t)
	f.apply(t, f.line())
	r := newStmtFixture(t)
	_, _, _, err := testStore.RecordRejection(r.ctx, r.payment.PaymentID, recordRejectionRequest(), "reviewer-1", "idem-down-"+r.payment.PaymentID, "corr")
	require.NoError(t, err)

	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, downSQL)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot roll back 000010")
	require.NoError(t, tx.Rollback(ctx))

	// A terminal payment with an open conflict alone also refuses.
	tx, err = testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	for _, stmt := range []string{
		`ALTER TABLE statement_payment_matches DISABLE TRIGGER USER`,
		`ALTER TABLE payment_attempt_subjects DISABLE TRIGGER USER`,
		`ALTER TABLE payment_finality_evidence DISABLE TRIGGER USER`,
		`DELETE FROM statement_payment_matches`,
		`DELETE FROM payment_attempt_subjects`,
		`DELETE FROM payment_finality_evidence WHERE finality_source = 'STATEMENT'`,
		`UPDATE payment_execution_states SET has_open_conflict = FALSE WHERE has_open_conflict AND status IN ('REJECTED', 'CANCELLED', 'RETURNED')`,
		`SAVEPOINT clean`,
	} {
		_, err = tx.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	_, err = tx.Exec(ctx, `UPDATE payment_execution_states SET has_open_conflict = TRUE WHERE payment_id = $1`, r.payment.PaymentID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, downSQL)
	require.Error(t, err)
	require.Contains(t, err.Error(), "terminal payment has an open conflict")
	_, err = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT clean`)
	require.NoError(t, err)

	// Nothing depends on it: the down runs, restores the old shape, and the up applies again.
	_, err = tx.Exec(ctx, downSQL)
	require.NoError(t, err)
	var exists bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT to_regclass('statement_payment_matches') IS NOT NULL OR to_regclass('payment_attempt_subjects') IS NOT NULL`).Scan(&exists))
	require.False(t, exists)
	var def string
	require.NoError(t, tx.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conname = 'payment_finality_evidence_finality_source_check'`).Scan(&def))
	require.NotContains(t, def, "STATEMENT")

	_, err = tx.Exec(ctx, upSQL)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(ctx, `SELECT to_regclass('statement_payment_matches') IS NOT NULL AND to_regclass('payment_attempt_subjects') IS NOT NULL`).Scan(&exists))
	require.True(t, exists)
}
