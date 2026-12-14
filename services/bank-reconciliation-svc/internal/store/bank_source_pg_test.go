//go:build integration

package store_test

// BR-11b: in bnk03 mode the BANK side is BNK-03's accepted statement. Its lines
// are projected into statement_lines (one row per BNK-03 line id) only to carry
// match state; the population records the statement, BNK-03's watermark, the
// exact reads and any statement deliberately excluded.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

func svcCtx(tenantID string) context.Context {
	return svcmiddleware.WithTenant(context.Background(), tenantID)
}

func bankLine(amount, ref string) domain.BankLine {
	return domain.BankLine{LineID: uuid.New().String(), StatementID: "stmt-30", Reference: ref,
		Amount: exact.Must(amount), Currency: "EUR", PostedDate: "2026-11-30"}
}

func bankPop(lines ...domain.BankLine) *domain.BankPopulation {
	return &domain.BankPopulation{StatementID: "stmt-30", Lines: lines,
		Excluded:  []domain.ExcludedStatement{{StatementID: "stmt-30-q", Status: "QUARANTINED", LineCount: 2}},
		Watermark: "statements=1:x;lines=2:y", Source: "banking-connector-svc/v1/control-populations/bank-statements?... + ..."}
}

func bnk03Run(t *testing.T, tenantID, leID, acctID, date string) *domain.ReconciliationRun {
	t.Helper()
	run, _, err := testStore.StartRun(context.Background(), tenantID, domain.StartRunRequest{TenantID: tenantID,
		LegalEntityID: leID, BankAccountID: acctID, StatementDate: date, CorrelationID: newCorr(), GLCashAccountCode: "1000"}, "creator-1")
	require.NoError(t, err)
	return run
}

func freezeBNK03(t *testing.T, tenantID string, run *domain.ReconciliationRun, bank *domain.BankPopulation) (*domain.ReconciliationPopulation, error) {
	t.Helper()
	// BR-02b: these tests are about projection, not balances; give the
	// statement balances its lines add up to, and the ledger the same.
	if bank == nil { // legacy mode: no bank side, no balances
		pop, _, err := testStore.FreezePopulation(context.Background(), tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil)
		return pop, err
	}
	if bank.Currency == "" {
		withBal := bnk03Bank("EUR", "0", bank.Lines...)
		withBal.StatementID, withBal.Excluded = bank.StatementID, bank.Excluded
		withBal.Watermark, withBal.Source = bank.Watermark, bank.Source
		for i := range withBal.Lines {
			withBal.Lines[i].StatementID = bank.StatementID
		}
		bank = withBal
	}
	pop, _, err := testStore.FreezePopulation(context.Background(), tenantID, run.RunID, "freezer-1", newCorr(),
		withGL(emptyBook(), run.StatementDate, "EUR", bank.ClosingBalance.String()), bank)
	return pop, err
}

func TestBankSource_ProjectsTheAcceptedStatementAndIgnoresTheRegister(t *testing.T) {
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	legacy := seedLineInCurrency(t, tenantID, leID, acctID, date, "EUR", exact.Must("999")) // hand-entered register line
	run := bnk03Run(t, tenantID, leID, acctID, date)
	long := strings.Repeat("R", 400) // BNK-03 raw_reference is TEXT
	l1, l2 := bankLine("5000", "ACME"), bankLine("-1200", long)

	pop, err := freezeBNK03(t, tenantID, run, bankPop(l1, l2))
	require.NoError(t, err)
	require.Equal(t, 2, pop.LineCount, "exactly the BNK-03 lines: the register line is not frozen")
	require.Equal(t, "3800", pop.TotalAmount.String())
	require.Equal(t, domain.BankSourceBNK03Label, pop.BankSource)
	require.Equal(t, "stmt-30", *pop.BankStatementID)
	require.Equal(t, "statements=1:x;lines=2:y", *pop.BankSourceWatermark)
	require.NotEmpty(t, *pop.BankSourceQuery)
	require.Len(t, pop.BankExcludedStatements, 1)
	require.Equal(t, 2, pop.BankExcludedStatements[0].LineCount)

	var src, stmtID, ref, corr, cash string
	require.NoError(t, testPool.QueryRow(context.Background(), `
		SELECT source_system, source_statement_id, bank_reference, correlation_id, gl_cash_account_code
		FROM statement_lines WHERE statement_line_id = $1`, l2.LineID).Scan(&src, &stmtID, &ref, &corr, &cash))
	require.Equal(t, "banking-connector-svc", src)
	require.Equal(t, "stmt-30", stmtID)
	require.Equal(t, long, ref, "a long bank reference is kept whole, never truncated")
	require.Equal(t, "bnk03:"+l2.LineID, corr)
	require.Equal(t, "1000", cash)

	var included bool
	require.NoError(t, testPool.QueryRow(context.Background(), `
		SELECT EXISTS (SELECT 1 FROM reconciliation_population_lines WHERE population_id = $1 AND statement_line_id = $2)`,
		pop.PopulationID, legacy.StatementLineID).Scan(&included))
	require.False(t, included)
}

// Reperforming reads the same BNK-03 lines again: one projected row each, and
// their match state survives.
func TestBankSource_ReprojectionIsIdempotentAndKeepsMatchState(t *testing.T) {
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	l1 := bankLine("5000", "ACME")
	first := bnk03Run(t, tenantID, leID, acctID, date)
	_, err := freezeBNK03(t, tenantID, first, bankPop(l1))
	require.NoError(t, err)
	require.NoError(t, testStore.MatchStatementLine(svcCtx(tenantID), tenantID, l1.LineID, uuid.New().String(), "matcher-1"))

	next, err := testStore.SupersedeRun(context.Background(), tenantID, first.RunID, "reperformer-1", newCorr())
	require.NoError(t, err)
	_, err = freezeBNK03(t, tenantID, next, bankPop(l1))
	require.NoError(t, err)

	var rows int
	var status string
	require.NoError(t, testPool.QueryRow(context.Background(), `
		SELECT COUNT(*), MIN(status) FROM statement_lines WHERE statement_line_id = $1`, l1.LineID).Scan(&rows, &status))
	require.Equal(t, 1, rows)
	require.Equal(t, "MATCHED", status)
}

// BNK-03 lines are immutable: a projected row that no longer matches its line
// is corruption, refused and never overwritten.
func TestBankSource_ProjectionConflictIsRefused(t *testing.T) {
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	l1 := bankLine("5000", "ACME")
	first := bnk03Run(t, tenantID, leID, acctID, date)
	_, err := freezeBNK03(t, tenantID, first, bankPop(l1))
	require.NoError(t, err)
	_, err = testPool.Exec(context.Background(), `UPDATE statement_lines SET amount = 5000.01 WHERE statement_line_id = $1`, l1.LineID)
	require.NoError(t, err)

	next, err := testStore.SupersedeRun(context.Background(), tenantID, first.RunID, "reperformer-1", newCorr())
	require.NoError(t, err)
	_, err = freezeBNK03(t, tenantID, next, bankPop(l1))
	require.ErrorIs(t, err, domain.ErrBankProjectionConflict)
	var amount string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT amount::text FROM statement_lines WHERE statement_line_id = $1`, l1.LineID).Scan(&amount))
	require.Equal(t, "5000.01", amount, "never overwritten")
}

// A no-activity day: the accepted statement has no lines.
func TestBankSource_EmptyAcceptedStatement(t *testing.T) {
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	pop, err := freezeBNK03(t, tenantID, bnk03Run(t, tenantID, leID, acctID, date), bankPop())
	require.NoError(t, err)
	require.Equal(t, 0, pop.LineCount)
	require.Equal(t, domain.BankSourceBNK03Label, pop.BankSource)
}

// Legacy mode never picks up projected BNK-03 lines, even for the same account
// and date (flag flipped back): the two sources never mix in one population.
func TestBankSource_LegacyModeIgnoresProjectedLines(t *testing.T) {
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	first := bnk03Run(t, tenantID, leID, acctID, date)
	_, err := freezeBNK03(t, tenantID, first, bankPop(bankLine("5000", "ACME")))
	require.NoError(t, err)
	register := seedLineInCurrency(t, tenantID, leID, acctID, date, "EUR", exact.Must("7"))

	next, err := testStore.SupersedeRun(context.Background(), tenantID, first.RunID, "reperformer-1", newCorr())
	require.NoError(t, err)
	pop, err := freezeBNK03(t, tenantID, next, nil) // legacy
	require.NoError(t, err)
	require.Equal(t, 1, pop.LineCount)
	require.Equal(t, "7", pop.TotalAmount.String())
	require.Equal(t, domain.BankSourceLegacyLabel, pop.BankSource)
	_ = register
}

func TestBankSource_DownMigrationRefusesWhileBNK03DataExists(t *testing.T) {
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	_, err := freezeBNK03(t, tenantID, bnk03Run(t, tenantID, leID, acctID, date), bankPop(bankLine("1", "R")))
	require.NoError(t, err)
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(context.Background(), readMigrationFile(t, "000022_bank_side_from_bnk03.down.sql"))
	_, _ = conn.Exec(context.Background(), "ROLLBACK")
	require.ErrorContains(t, err, "refusing to roll back 000022")
}
