//go:build integration

package store_test

// BR-01 / SPEC_DEVIATIONS A16, storage and evidence side. These run against
// real Postgres (embedded by TestMain unless TEST_DATABASE_URL is set).
//
// Amounts are written and read with raw SQL using decimal strings, so the
// assertions don't depend on the Go amount types (they were written before the
// float64 -> exact.Decimal change and passed unchanged after it). Lines are
// created with the existing seed helpers, then given their exact test amount.

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// setLineAmount overwrites a seeded line's amount with an exact decimal string.
func setLineAmount(t *testing.T, lineID, amount string) {
	t.Helper()
	_, err := testPool.Exec(context.Background(),
		`UPDATE statement_lines SET amount = $1::numeric WHERE statement_line_id = $2`, amount, lineID)
	require.NoError(t, err)
}

// A 3-decimal currency must survive storage. With amount NUMERIC(18,2),
// Postgres silently rounds 1.234 BHD to 1.23 at write time, so the bank's real
// figure is gone before any matching happens (Example A, step 1).
func TestExactMoney_StatementLineStoresThreeDecimalAmountExactly(t *testing.T) {
	ctx := context.Background()
	line := seedLineInCurrency(t, newTenant(), newLE(), newAcct(), "2026-11-30", "BHD", exact.Must("1"))
	setLineAmount(t, line.StatementLineID, "1.234")

	var stored string
	var exact bool
	require.NoError(t, testPool.QueryRow(ctx,
		`SELECT amount::text, amount = 1.234::numeric FROM statement_lines WHERE statement_line_id = $1`,
		line.StatementLineID).Scan(&stored, &exact))
	require.Truef(t, exact, "1.234 BHD must be stored exactly; the column holds %s", stored)
}

// Guard for migration 000016: widening must not change how existing amounts
// read back. The API, outbox payloads and evidence are built from this value,
// so a typmod like NUMERIC(38,12) (which would print 100.00 as
// "100.000000000000") would silently change every consumer's view of every
// line. Two-decimal amounts must read back byte-identically, and a value
// written with fewer decimals is still normalised to two, as NUMERIC(18,2) did.
func TestExactMoney_TwoDecimalAmountsReadBackUnchanged(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ write, want string }{
		{"100.50", "100.50"},
		{"-42.07", "-42.07"},
		{"80", "80.00"},
		{"12.5", "12.50"},
		{"1.234", "1.234"}, // three decimals are kept, not padded or rounded
	} {
		t.Run(tc.write, func(t *testing.T) {
			line := seedLineInCurrency(t, newTenant(), newLE(), newAcct(), "2026-11-30", "USD", exact.Must("1"))
			setLineAmount(t, line.StatementLineID, tc.write)
			var got string
			require.NoError(t, testPool.QueryRow(ctx,
				`SELECT amount::text FROM statement_lines WHERE statement_line_id = $1`,
				line.StatementLineID).Scan(&got))
			require.Equal(t, tc.want, got)
		})
	}
}

// Guard for migration 000016: the column is bounded to the canonical money
// capacity (NUMERIC(38,12): at most 12 decimals, |v| < 1e26) by a CHECK, and
// a value outside it is refused, not rounded.
func TestExactMoney_AmountOutsideCanonicalPrecisionIsRefused(t *testing.T) {
	for _, amount := range []string{"1.0000000000001", "100000000000000000000000000"} {
		t.Run(amount, func(t *testing.T) {
			line := seedLineInCurrency(t, newTenant(), newLE(), newAcct(), "2026-11-30", "USD", exact.Must("1"))
			_, err := testPool.Exec(context.Background(),
				`UPDATE statement_lines SET amount = $1::numeric WHERE statement_line_id = $2`,
				amount, line.StatementLineID)
			require.ErrorContains(t, err, "statement_lines_amount_money_precision")
		})
	}
}

// Guard for 000016's down migration: rolling back to NUMERIC(18,2) would
// round every 3-decimal bank amount, silently changing source evidence, so it
// must refuse while such an amount exists. Run on a dedicated connection and
// rolled back, so the shared schema is untouched whatever happens.
func TestExactMoney_DownMigrationRefusesToRoundThreeDecimalAmounts(t *testing.T) {
	ctx := context.Background()
	line := seedLineInCurrency(t, newTenant(), newLE(), newAcct(), "2026-11-30", "BHD", exact.Must("1"))
	setLineAmount(t, line.StatementLineID, "1.234")

	down, err := os.ReadFile("../../deployments/migrations/000016_statement_line_money_precision.down.sql")
	require.NoError(t, err)

	conn, err := testPool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(ctx, string(down))
	_, _ = conn.Exec(ctx, "ROLLBACK") // the script's own BEGIN is left aborted by the RAISE
	require.ErrorContains(t, err, "refusing to narrow statement_lines.amount")

	var stored string
	require.NoError(t, testPool.QueryRow(ctx,
		`SELECT amount::text FROM statement_lines WHERE statement_line_id = $1`,
		line.StatementLineID).Scan(&stored))
	require.Equal(t, "1.234", stored, "the refused rollback must leave the amount untouched")
}

// BNK-05 NFR "deterministic population reproduction": the frozen population's
// control total must equal the exact sum of the rows it froze. Computing it
// through float64 records 9876543210987654 for a line the database holds as
// 98,765,432,109,876.53 (exactly 9876543210987653 cents), so the evidence
// can't be reproduced from the data (Example B).
func TestExactMoney_FrozenPopulationTotalEqualsExactSumOfLines(t *testing.T) {
	ctx := context.Background()
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-10-31"
	line := seedLineInCurrency(t, tenantID, leID, acctID, date, "IDR", exact.Must("1"))
	setLineAmount(t, line.StatementLineID, "98765432109876.53")

	run := mustRun(t, tenantID, leID, acctID, date, "creator-1")
	pop, _, err := testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil)
	require.NoError(t, err)

	var recorded, exact string
	require.NoError(t, testPool.QueryRow(ctx,
		`SELECT p.total_amount_cents::text,
		        (SELECT SUM(sl.amount * 100) FROM statement_lines sl
		           JOIN reconciliation_population_lines pl ON pl.statement_line_id = sl.statement_line_id
		          WHERE pl.population_id = p.population_id AND pl.included)::numeric(38,0)::text
		   FROM reconciliation_populations p WHERE p.population_id = $1`,
		pop.PopulationID).Scan(&recorded, &exact))
	require.Equalf(t, exact, recorded,
		"population total must equal the exact sum of its frozen lines (exact %s, recorded %s)", exact, recorded)
}

// The certification limit must be compared exactly. The run pins a limit of
// 98,765,432,109,876.53 and one unmatched line of .54 is left: one cent over,
// so certification must be blocked. Converting the limit through float64 turns
// it into ...654 "cents", the same as the exposure, and the run certifies.
func TestExactMoney_CertifyBlocksExposureOneCentOverLimit(t *testing.T) {
	ctx := context.Background()
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-09-30"
	pol := mustPolicy(t, tenantID, leID, 10, exact.Must("1.0"), exact.Must("1"), "IDR")
	run := mustRun(t, tenantID, leID, acctID, date, "creator-1")
	_, err := testStore.BindPolicy(ctx, tenantID, run.RunID, pol.PolicyID)
	require.NoError(t, err)
	// Pin the exact limit on the run, which is what certification reads.
	_, err = testPool.Exec(ctx,
		`UPDATE reconciliation_runs SET max_unresolved_amount = $1::numeric WHERE run_id = $2`,
		"98765432109876.53", run.RunID)
	require.NoError(t, err)

	line := seedLineInCurrency(t, tenantID, leID, acctID, date, "IDR", exact.Must("1"))
	setLineAmount(t, line.StatementLineID, "98765432109876.54")
	_, _, err = testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil)
	require.NoError(t, err)

	_, _, err = testStore.CertifyRun(ctx, tenantID, run.RunID, "certifier-1", newCorr())
	require.ErrorIsf(t, err, domain.ErrMaterialResidualBlocked,
		"unresolved exposure ...876.54 is one cent over the ...876.53 limit and must block certification")
}

// BR-01 step 5. A population of 3-decimal lines records its evidence exactly:
// each line's amount and the control total in full, the legacy cents as NULL
// (never a rounded figure), hash_version 2, and a hash anyone can recompute
// from the stored rows alone (BNK-05 "deterministic population reproduction").
func TestExactMoney_ThreeDecimalPopulationEvidenceIsExactAndReproducible(t *testing.T) {
	ctx := context.Background()
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-08-31"
	for _, amount := range []string{"1.234", "2.001", "-0.5"} {
		line := seedLineInCurrency(t, tenantID, leID, acctID, date, "BHD", exact.Must("1"))
		setLineAmount(t, line.StatementLineID, amount)
	}
	run := mustRun(t, tenantID, leID, acctID, date, "creator-1")
	pop, _, err := testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil)
	require.NoError(t, err)

	// What the API returns.
	require.NotNil(t, pop.TotalAmount)
	require.Equal(t, "2.735", pop.TotalAmount.String())
	require.Nil(t, pop.TotalAmountCents, "2.735 has no exact cents value; the legacy field must be null, not 274")
	require.Equal(t, domain.PopulationHashVersion, pop.HashVersion)

	// What is stored, read back independently of the store code.
	var total, hashVersion string
	var cents *int64
	require.NoError(t, testPool.QueryRow(ctx,
		`SELECT total_amount::text, total_amount_cents, hash_version::text FROM reconciliation_populations WHERE population_id = $1`,
		pop.PopulationID).Scan(&total, &cents, &hashVersion))
	require.Equal(t, "2.735", total)
	require.Nil(t, cents)
	require.Equal(t, "2", hashVersion)

	rows, err := testPool.Query(ctx, `
		SELECT statement_line_id::text, source_record_id, amount::text, amount_cents, currency, line_status, included
		  FROM reconciliation_population_lines WHERE population_id = $1`, pop.PopulationID)
	require.NoError(t, err)
	defer rows.Close()
	var items []domain.PopulationLineItem
	for rows.Next() {
		var it domain.PopulationLineItem
		var amountText string
		require.NoError(t, rows.Scan(&it.StatementLineID, &it.SourceRecordID, &amountText, &it.AmountCents, &it.Currency, &it.LineStatus, &it.Included))
		a := exact.Must(amountText)
		it.Amount = &a
		if a.Scale() > 2 {
			require.Nilf(t, it.AmountCents, "line %s has 3 decimals; its cents must be null, not rounded", amountText)
		} else {
			want, _ := a.Cents()
			require.NotNilf(t, it.AmountCents, "line %s has an exact cents value; it must be recorded", amountText)
			require.Equal(t, want, *it.AmountCents)
		}
		items = append(items, it)
	}
	require.NoError(t, rows.Err())
	require.Len(t, items, 3)
	require.Equal(t, pop.BankPopulationHash, domain.HashPopulationLines(items),
		"the population hash must be reproducible from the stored lines alone")
}

// BR-01 step 5. A many-to-one match allocation (A2b part 2) keeps its exact
// 3-decimal net movement; the legacy cents is NULL rather than rounded.
func TestExactMoney_ThreeDecimalAllocationIsStoredExactly(t *testing.T) {
	f := setupIsolationFixture(t, "exact-allocation")
	ctx := svcmiddleware.WithTenant(context.Background(), f.tenantID)
	j1, j2 := uuid.New().String(), uuid.New().String()
	require.NoError(t, testStore.ProposeMultiMatch(ctx, f.tenantID, f.statementLineID, []domain.JournalAllocation{
		// BR-03a: allocations must add up to the line (1000) exactly.
		{JournalID: j1, NetAmount: exact.Must("999.999")},
		{JournalID: j2, NetAmount: exact.Must("0.001")},
	}, "maker-1"))

	for journalID, want := range map[string]string{j1: "999.999", j2: "0.001"} {
		var got string
		var cents *int64
		require.NoError(t, testPool.QueryRow(context.Background(),
			`SELECT net_amount::text, net_amount_cents FROM statement_line_matched_journals WHERE journal_id = $1`,
			journalID).Scan(&got, &cents))
		require.Equal(t, want, got)
		require.Nil(t, cents)
	}
}

// BR-01 step 5. Rolling back 000017 or 000018 while exact-only evidence
// exists would leave rows with no amount at all, so both refuse. Each runs on
// a dedicated connection and is rolled back. (The two tests above leave such
// rows behind; this one also creates its own so it doesn't depend on order.)
func TestExactMoney_EvidenceDownMigrationsRefuseToDropExactAmounts(t *testing.T) {
	ctx := context.Background()
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-07-31"
	line := seedLineInCurrency(t, tenantID, leID, acctID, date, "BHD", exact.Must("1"))
	setLineAmount(t, line.StatementLineID, "1.234")
	run := mustRun(t, tenantID, leID, acctID, date, "creator-1")
	_, _, err := testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil)
	require.NoError(t, err)

	f := setupIsolationFixture(t, "exact-allocation-down")
	require.NoError(t, testStore.ProposeMultiMatch(svcmiddleware.WithTenant(ctx, f.tenantID), f.tenantID, f.statementLineID,
		// BR-03a: allocations must add up to the line (1000) exactly.
		[]domain.JournalAllocation{{JournalID: uuid.New().String(), NetAmount: exact.Must("1.234")}, {JournalID: uuid.New().String(), NetAmount: exact.Must("998.766")}},
		"maker-1"))

	for file, want := range map[string]string{
		"000017_exact_reconciliation_evidence.down.sql": "refusing to drop exact reconciliation evidence",
		"000018_exact_allocation_evidence.down.sql":     "refusing to drop exact allocation evidence",
	} {
		t.Run(file, func(t *testing.T) {
			down, err := os.ReadFile("../../deployments/migrations/" + file)
			require.NoError(t, err)
			conn, err := testPool.Acquire(ctx)
			require.NoError(t, err)
			defer conn.Release()
			_, err = conn.Exec(ctx, string(down))
			_, _ = conn.Exec(ctx, "ROLLBACK")
			require.ErrorContains(t, err, want)
		})
	}
}
