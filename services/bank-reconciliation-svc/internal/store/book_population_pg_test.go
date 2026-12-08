//go:build integration

package store_test

// BR-02a (SPEC_DEVIATIONS A1, part a) against real Postgres: the BOOK side is
// frozen with the bank side, and certification accounts for every book item.
// The BOOK side is handed to the store as general-ledger-svc would return it;
// reading it from the ledger is covered by internal/bookpop's tests.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// emptyBook is a BOOK side with no postings on cash account 1000, the account
// every seeded statement line names. Tests about other behaviour freeze with it.
func emptyBook() *domain.BookPopulation {
	return &domain.BookPopulation{CashAccountCode: "1000", Watermark: "gl1:test-empty", Source: "test"}
}

func bookItem(journalID, amount string) domain.BookItem {
	return domain.BookItem{RecordID: uuid.New().String(), JournalID: journalID, Reference: "ref-" + journalID[:8],
		AccountCode: "1000", Amount: exact.Must(amount), Currency: "EUR", TransactionDate: "2026-11-30"}
}

func book(items ...domain.BookItem) *domain.BookPopulation {
	return &domain.BookPopulation{CashAccountCode: "1000", Watermark: "gl1:n=" + uuid.New().String()[:6], Source: "test", Items: items}
}

// scenario is the worked example from the BR-02 analysis: EUR account, 30 Nov.
// Bank: +5,000 receipt and -1,200 payment, each matched to its journal.
type scenario struct {
	tenantID, leID, acctID, date string
	ctx                          context.Context
	run                          *domain.ReconciliationRun
	j1, j2                       string // the receipt's and the payment's journals
	// bank is the BNK-03 statement frozen for the day (BR-03a: a reperformed
	// run re-freezes this same statement, whose lines are already matched).
	bank *domain.BankPopulation
}

func newScenario(t *testing.T, maxCount int, maxPct, maxAmount string) *scenario {
	t.Helper()
	sc := &scenario{tenantID: newTenant(), leID: newLE(), acctID: newAcct(), date: "2026-11-30",
		j1: uuid.New().String(), j2: uuid.New().String()}
	sc.ctx = svcmiddleware.WithTenant(context.Background(), sc.tenantID)
	pol := mustPolicy(t, sc.tenantID, sc.leID, maxCount, exact.Must(maxPct), exact.Must(maxAmount), "EUR")
	sc.run = mustRun(t, sc.tenantID, sc.leID, sc.acctID, sc.date, "creator-1")
	_, err := testStore.BindPolicy(context.Background(), sc.tenantID, sc.run.RunID, pol.PolicyID)
	require.NoError(t, err)
	return sc
}

// freezeAndMatch freezes the day from a BNK-03 statement (opening 10,000, the
// two lines, closing 13,800) and b, with a GL cash balance of 10,000 plus b's
// items (BR-02b: what the ledger holds when everything booked on the day is in
// the book population), and matches each line to its journal.
func (sc *scenario) freezeAndMatch(t *testing.T, b *domain.BookPopulation) *domain.ReconciliationPopulation {
	t.Helper()
	return sc.freezeAndMatchWith(t, withGL(b, sc.date, "EUR", glOf("10000", b)))
}

// freezeAndMatchWith is freezeAndMatch with b's GL balance already set.
func (sc *scenario) freezeAndMatchWith(t *testing.T, b *domain.BookPopulation) *domain.ReconciliationPopulation {
	t.Helper()
	receipt, payment := lineIn("EUR", "5000"), lineIn("EUR", "-1200")
	sc.bank = bnk03Bank("EUR", "10000", receipt, payment)
	pop, _, err := testStore.FreezePopulation(context.Background(), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), b, sc.bank)
	require.NoError(t, err)
	require.NoError(t, testStore.MatchStatementLine(sc.ctx, sc.tenantID, receipt.LineID, sc.j1, "matcher-1"))
	require.NoError(t, testStore.MatchStatementLine(sc.ctx, sc.tenantID, payment.LineID, sc.j2, "matcher-1"))
	return pop
}

// nextDay is a run for the same account on a later statement date.
func (sc *scenario) nextDay(t *testing.T, date string) *scenario {
	t.Helper()
	next := &scenario{tenantID: sc.tenantID, leID: sc.leID, acctID: sc.acctID, date: date, ctx: sc.ctx}
	next.run = mustRun(t, next.tenantID, next.leID, next.acctID, next.date, "creator-1")
	return next
}

func (sc *scenario) certify() error {
	_, _, err := testStore.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	return err
}

// The defect BR-02a fixes. Every bank line is matched, so a bank-only check
// certifies, yet the books also hold the payment twice and an uncleared
// cheque. Those exist only in the books and must block certification.
func TestBookSide_BooksOnlyItemsBlockCertification(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(
		bookItem(sc.j1, "5000"),
		bookItem(sc.j2, "-1200"),
		bookItem(uuid.New().String(), "-1200"), // the same payment posted twice
		bookItem(uuid.New().String(), "-300"),  // cheque #4471, not yet cashed
	))
	require.ErrorIs(t, sc.certify(), domain.ErrMaterialResidualBlocked)
}

// The same day with books that agree: it certifies.
func TestBookSide_BooksThatAgreeCertify(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	require.NoError(t, sc.certify())
}

// A count tolerance must not let a material books-only amount through: the
// duplicate's 1,200 counts toward the unresolved exposure, over the 1,000 limit.
func TestBookSide_BooksOnlyAmountCountsTowardExposure(t *testing.T) {
	sc := newScenario(t, 10, "1", "1000")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"), bookItem(uuid.New().String(), "-1200")))
	require.ErrorIs(t, sc.certify(), domain.ErrMaterialResidualBlocked)

	// Within the exposure limit, but BR-02b: a 300 books-only item nobody has
	// explained leaves the closing balance 300 away from the book balance, and
	// no tolerance turns that into a pass (ZS-CONTROL-001 invariant 5). It must
	// be declared and approved as a reconciling item (BR-02c) to certify.
	within := newScenario(t, 10, "1", "1000")
	within.freezeAndMatch(t, book(bookItem(within.j1, "5000"), bookItem(within.j2, "-1200"), bookItem(uuid.New().String(), "-300")))
	require.ErrorIs(t, within.certify(), domain.ErrBalanceUnexplainedDifference, "a 300 books-only item is within a 1,000 limit, but unexplained")
}

// A books-only item in another currency can't be assessed without FX.
func TestBookSide_ForeignCurrencyBooksItemIsUnassessable(t *testing.T) {
	sc := newScenario(t, 10, "1", "1000")
	usd := bookItem(uuid.New().String(), "-1")
	usd.Currency = "USD"
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"), usd))
	require.ErrorIs(t, sc.certify(), domain.ErrUnresolvedExposureUnassessable)
}

// The BOOK side's evidence: summary on the population, every item stored,
// the hash reproducible from the stored rows, and the rows append-only.
func TestBookSide_EvidenceIsFrozenAndReproducible(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	b := book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"), bookItem(uuid.New().String(), "-0.005"))
	pop := sc.freezeAndMatch(t, b)

	require.Equal(t, 2, pop.PopulationSides)
	require.Equal(t, "1000", *pop.BookCashAccountCode)
	require.Equal(t, 3, *pop.BookLineCount)
	require.Equal(t, "3799.995", pop.BookTotalAmount.String())
	require.Equal(t, b.Watermark, *pop.BookWatermark)
	require.Equal(t, "test", *pop.BookSource)
	require.Equal(t, domain.HashBookItems(b.Items), *pop.BookPopulationHash)

	// Re-read independently of the store code and recompute the hash.
	rows, err := testPool.Query(context.Background(), `
		SELECT record_id, journal_id, reference, account_code, amount::text, currency,
		       to_char(transaction_date, 'YYYY-MM-DD'), row_hash
		FROM reconciliation_book_population_lines WHERE population_id = $1`, pop.PopulationID)
	require.NoError(t, err)
	defer rows.Close()
	var stored []domain.BookItem
	for rows.Next() {
		var it domain.BookItem
		var amount, rowHash string
		require.NoError(t, rows.Scan(&it.RecordID, &it.JournalID, &it.Reference, &it.AccountCode, &amount, &it.Currency, &it.TransactionDate, &rowHash))
		it.Amount = exact.Must(amount)
		require.Equal(t, domain.BookItemRowHash(it), rowHash)
		stored = append(stored, it)
	}
	require.NoError(t, rows.Err())
	require.Len(t, stored, 3)
	require.Equal(t, *pop.BookPopulationHash, domain.HashBookItems(stored), "the book hash must be reproducible from the stored rows")

	_, err = testPool.Exec(context.Background(), `UPDATE reconciliation_book_population_lines SET amount = 0 WHERE population_id = $1`, pop.PopulationID)
	require.ErrorContains(t, err, "append-only")

	// The API's population read returns the same book summary.
	got, err := testStore.GetPopulation(context.Background(), sc.tenantID, pop.PopulationID)
	require.NoError(t, err)
	require.Equal(t, *pop.BookPopulationHash, *got.BookPopulationHash)
}

// A population frozen before BR-02a (bank only) can't be certified.
func TestBookSide_OneSidedLegacyPopulationIsRefused(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	pop := sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	// Make it look like a pre-BR-02a row. Populations are append-only, so the
	// trigger is bypassed for this one statement, on a dedicated connection.
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(context.Background(), `SET session_replication_role = replica`)
	require.NoError(t, err)
	_, err = conn.Exec(context.Background(), `
		UPDATE reconciliation_populations
		   SET population_sides = 1, book_cash_account_code = NULL, book_line_count = NULL, book_total_amount = NULL,
		       book_population_hash = NULL, book_watermark = NULL, book_source = NULL
		 WHERE population_id = $1`, pop.PopulationID)
	_, _ = conn.Exec(context.Background(), `RESET session_replication_role`)
	require.NoError(t, err)

	require.ErrorIs(t, sc.certify(), domain.ErrBookPopulationRequired)
}

// The cash account: from the run, else from the lines; never two of them.
func TestBookSide_ResolveRunCashAccount(t *testing.T) {
	ctx := context.Background()

	t.Run("from the lines", func(t *testing.T) {
		tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-29"
		seedLineInCurrency(t, tenantID, leID, acctID, date, "EUR", exact.Must("1"))
		run := mustRun(t, tenantID, leID, acctID, date, "creator-1")
		got, err := testStore.ResolveRunCashAccount(ctx, tenantID, run.RunID)
		require.NoError(t, err)
		require.Equal(t, "1000", got)
	})

	t.Run("from the run, on a day with no bank lines", func(t *testing.T) {
		tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-28"
		run, _, err := testStore.StartRun(ctx, tenantID, domain.StartRunRequest{TenantID: tenantID, LegalEntityID: leID,
			BankAccountID: acctID, StatementDate: date, CorrelationID: newCorr(), GLCashAccountCode: "1000"}, "creator-1")
		require.NoError(t, err)
		require.Equal(t, "1000", *run.GLCashAccountCode)
		got, err := testStore.ResolveRunCashAccount(ctx, tenantID, run.RunID)
		require.NoError(t, err)
		require.Equal(t, "1000", got)

		// A books-only posting on an empty bank day still blocks.
		_, _, err = testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), book(bookItem(uuid.New().String(), "-1200")), nil)
		require.NoError(t, err)
		_, _, err = testStore.CertifyRun(ctx, tenantID, run.RunID, "certifier-1", newCorr())
		require.ErrorIs(t, err, domain.ErrMaterialResidualBlocked)
	})

	t.Run("unknown", func(t *testing.T) {
		tenantID, leID, acctID := newTenant(), newLE(), newAcct()
		run := mustRun(t, tenantID, leID, acctID, "2026-11-27", "creator-1")
		_, err := testStore.ResolveRunCashAccount(ctx, tenantID, run.RunID)
		require.ErrorIs(t, err, domain.ErrRunCashAccountUnknown)
	})

	t.Run("lines disagree", func(t *testing.T) {
		tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-26"
		seedLineInCurrency(t, tenantID, leID, acctID, date, "EUR", exact.Must("1"))
		seedLineOnCashAccount(t, tenantID, leID, acctID, date, "2000")
		run := mustRun(t, tenantID, leID, acctID, date, "creator-1")
		_, err := testStore.ResolveRunCashAccount(ctx, tenantID, run.RunID)
		require.ErrorIs(t, err, domain.ErrCashAccountConflict)
	})

	t.Run("freeze re-checks the lines against the book side's account", func(t *testing.T) {
		tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-25"
		seedLineOnCashAccount(t, tenantID, leID, acctID, date, "2000")
		run := mustRun(t, tenantID, leID, acctID, date, "creator-1")
		_, _, err := testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil) // read for 1000
		require.ErrorIs(t, err, domain.ErrCashAccountConflict)
	})
}

func seedLineOnCashAccount(t *testing.T, tenantID, leID, acctID, date, cashAccount string) {
	t.Helper()
	parsed, err := time.Parse("2006-01-02", date)
	require.NoError(t, err)
	created, err := testStore.CreateStatementLine(context.Background(), &domain.StatementLine{
		StatementLineID: uuid.New().String(), TenantID: tenantID, LegalEntityID: leID, BankAccountID: acctID,
		StatementDate: parsed, Amount: exact.Must("1"), CurrencyCode: "EUR", BankReference: "REF-" + uuid.New().String()[:6],
		GLCashAccountCode: &cashAccount, Status: domain.StatementLineStatusUnmatched, CorrelationID: newCorr(),
	}, "ingest-fixture")
	require.NoError(t, err)
	require.True(t, created)
}

// Rolling back 000019 would drop the frozen book side a certificate rests on.
func TestBookSide_DownMigrationRefusesWhileTwoSidedPopulationsExist(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(context.Background(), readMigrationFile(t, "000019_book_population.down.sql"))
	_, _ = conn.Exec(context.Background(), "ROLLBACK")
	require.ErrorContains(t, err, "refusing to drop the frozen book side")
}

// matched_line_count is the bank lines matched. BR-02a added the book side's
// matched items to it (2 bank lines + 2 book items reported 4); BR-02c fixed it.
func TestBookSide_CertificateCountsMatchedBankLinesOnly(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	cert, _, err := testStore.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.Equal(t, 2, cert.MatchedLineCount)
	require.Equal(t, 0, cert.ApprovedReconcilingItemCount)
}
