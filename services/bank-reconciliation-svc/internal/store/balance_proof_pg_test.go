//go:build integration

package store_test

// BR-02b: the balance proof. ZS-CONTROL-001 §14 "Statement closing balance =
// book cash balance +/- approved reconciling items", exactly (invariant 5: a
// tolerance never converts missing or unauthorized records into valid
// records); a proof that cannot be evaluated is INDETERMINATE and never a pass
// (§1, negative path 09).

import (
	"context"
	"math/big"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// lineIn is a BNK-03 line in a currency.
func lineIn(currency, amount string) domain.BankLine {
	l := bankLine(amount, "REF-"+uuid.New().String()[:6])
	l.Currency = currency
	return l
}

// bnk03Bank is an accepted BNK-03 statement: its own id, the given opening
// balance and lines, and the closing balance they add up to (the identity
// bankpop guarantees).
func bnk03Bank(currency, opening string, lines ...domain.BankLine) *domain.BankPopulation {
	id := uuid.New().String()
	sum := new(big.Rat).Set(exact.Must(opening).Rat())
	for i := range lines {
		lines[i].StatementID = id
		sum.Add(sum, lines[i].Amount.Rat())
	}
	closing, err := exact.FromRat(sum)
	if err != nil {
		panic(err)
	}
	return &domain.BankPopulation{StatementID: id, Lines: lines, Currency: currency,
		OpeningBalance: exact.Must(opening), ClosingBalance: closing,
		Watermark: "statements=1:s;lines=1:l", Source: "banking-connector-svc/v1/control-populations/bank-statements + lines"}
}

// withGL returns b with the GL cash balance at date (one currency).
func withGL(b *domain.BookPopulation, date, currency, balance string) *domain.BookPopulation {
	c := *b
	c.Balance = &domain.BookBalance{AccountCode: c.CashAccountCode, AsOf: date,
		Balances: map[string]exact.Decimal{currency: exact.Must(balance)}, Watermark: "gl13:n=1;test", Source: "test"}
	return &c
}

// glOf is opening + Σ the book items (what the ledger holds when everything
// booked on the day is in the book population).
func glOf(opening string, b *domain.BookPopulation) string {
	sum := new(big.Rat).Set(exact.Must(opening).Rat())
	for _, it := range b.Items {
		sum.Add(sum, it.Amount.Rat())
	}
	d, err := exact.FromRat(sum)
	if err != nil {
		panic(err)
	}
	return d.String()
}

// freezeLines freezes run from a BNK-03 statement with opening 0 and the given
// lines, whose every line is also booked (GL balance = closing balance), and
// returns the line ids (the projected statement_line_ids).
func freezeLines(t *testing.T, tenantID string, run *domain.ReconciliationRun, currency string, amounts ...string) []string {
	t.Helper()
	var lines []domain.BankLine
	for _, a := range amounts {
		lines = append(lines, lineIn(currency, a))
	}
	bank := bnk03Bank(currency, "0", lines...)
	_, _, err := testStore.FreezePopulation(context.Background(), tenantID, run.RunID, "freezer-1", newCorr(),
		withGL(emptyBook(), run.StatementDate, currency, bank.ClosingBalance.String()), bank)
	require.NoError(t, err)
	ids := make([]string, len(lines))
	for i, l := range lines {
		ids[i] = l.LineID
	}
	return ids
}

func proofOf(t *testing.T, sc *scenario) *domain.BalanceProof {
	t.Helper()
	p, err := testStore.GetBalanceProof(context.Background(), sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	return p
}

// Closing balance = book balance with nothing to explain: PASS, recorded on
// the certificate (and returned again by the idempotent replay).
func TestBalanceProof_PassIsRecordedOnTheCertificate(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))

	p := proofOf(t, sc)
	require.Equal(t, domain.BalancePass, p.Result)
	require.Equal(t, "EUR", p.Currency)
	require.Equal(t, "10000", p.StatementOpeningBalance.String())
	require.Equal(t, "13800", p.StatementClosingBalance.String())
	require.Equal(t, "13800", p.BookBalance.String())
	require.Equal(t, "0", p.UnexplainedDifference.String())

	cert, created, err := testStore.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.BalancePass, *cert.BalanceResult)
	require.Equal(t, "EUR", *cert.BalanceCurrency)
	require.Equal(t, "13800", cert.StatementClosingBalance.String())
	require.Equal(t, "13800", cert.BookBalance.String())
	require.Equal(t, 0, *cert.OpenReconcilingItemCount)
	require.Equal(t, "0", cert.UnexplainedDifference.String())

	again, created, err := testStore.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, domain.BalancePass, *again.BalanceResult)
	require.Equal(t, "13800", again.BookBalance.String())

	var payload string
	require.NoError(t, testPool.QueryRow(context.Background(), `
		SELECT convert_from(payload, 'UTF8') FROM eventing_outbox WHERE tenant_id = $1 AND event_type LIKE '%run.certified'
		ORDER BY created_at DESC LIMIT 1`, sc.tenantID).Scan(&payload))
	require.Contains(t, payload, `"balance_result":"PASS"`)
	require.Contains(t, payload, `"unexplained_difference":0`)
}

// The reason BR-02b exists: every line of the day matches, so line matching is
// satisfied, but the ledger also holds the receipt a second time, dated an
// earlier day (outside the day's book population). Only the balance shows it.
func TestBalanceProof_DuplicatePostingOutsideTheWindowFails(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	b := book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"))
	sc.freezeAndMatchWith(t, withGL(b, sc.date, "EUR", "18800"))

	err := sc.certify()
	require.ErrorIs(t, err, domain.ErrBalanceUnexplainedDifference)
	require.ErrorContains(t, err, "unexplained -5000")
	p := proofOf(t, sc)
	require.Equal(t, domain.BalanceFail, p.Result)
	require.Equal(t, domain.BalanceReasonUnexplainedDifference, p.Reason)
	require.Equal(t, "-5000", p.UnexplainedDifference.String())
	assertNotCertified(t, sc)
}

// Exact, no tolerance: one cent (and one thousandth) is a difference.
func TestBalanceProof_IsExact(t *testing.T) {
	for _, gl := range []string{"13799.99", "13800.001"} {
		sc := newScenario(t, 10, "1", "1000000") // generous matching tolerances do not apply to the balance
		sc.freezeAndMatchWith(t, withGL(book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")), sc.date, "EUR", gl))
		require.ErrorIs(t, sc.certify(), domain.ErrBalanceUnexplainedDifference, "GL %s", gl)
	}
}

// An outstanding cheque explains the difference only once a second person has
// approved it; then the run passes with approved exceptions and the
// certificate records what it relied on.
func TestBalanceProof_OnlyApprovedItemsExplain(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t) // GL 13500, bank 13800
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)

	p := proofOf(t, sc)
	require.Equal(t, domain.BalanceFail, p.Result, "a pending declaration explains nothing")
	require.Equal(t, "300", p.UnexplainedDifference.String())

	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	p = proofOf(t, sc)
	require.Equal(t, domain.BalancePassWithApprovedExceptions, p.Result)
	require.Equal(t, []string{item.ReconcilingItemID}, p.OpenReconcilingItemIDs)
	require.Equal(t, "-300", p.OpenReconcilingItemAmount.String())

	cert, _, err := testStore.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.Equal(t, domain.BalancePassWithApprovedExceptions, *cert.BalanceResult)
	require.Equal(t, 1, *cert.OpenReconcilingItemCount)
	require.Equal(t, "-300", cert.OpenReconcilingItemAmount.String())
}

// An item approved on an earlier day and still not presented explains the
// next day's difference too (carried forward), without being re-declared.
func TestBalanceProof_CarriesForwardOpenItems(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	require.NoError(t, sc.certify())

	// 1 Dec: no activity at the bank or in the books.
	next := sc.nextDay(t, "2026-12-01")
	_, _, err = testStore.FreezePopulation(context.Background(), next.tenantID, next.run.RunID, "freezer-1", newCorr(),
		withGL(book(), next.date, "EUR", "13500"), bnk03Bank("EUR", "13800"))
	require.NoError(t, err)
	p := proofOf(t, next)
	require.Equal(t, domain.BalancePassWithApprovedExceptions, p.Result)
	require.Equal(t, []string{item.ReconcilingItemID}, p.OpenReconcilingItemIDs)
	require.NoError(t, next.certify())
}

// A reperformed run re-declares its items; the replaced run's declarations
// don't count as well, or the same difference would be explained twice.
func TestBalanceProof_SupersededRunsItemsDoNotCount(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)

	newRun, err := testStore.SupersedeRun(context.Background(), sc.tenantID, sc.run.RunID, "reperformer-1", newCorr())
	require.NoError(t, err)
	re := &scenario{tenantID: sc.tenantID, leID: sc.leID, acctID: sc.acctID, date: sc.date, ctx: sc.ctx, run: newRun,
		j1: sc.j1, j2: sc.j2}
	cheque2 := bookItem(cheque.JournalID, "-300")
	// The reperformed run freezes the SAME BNK-03 statement: its lines (and
	// their matches, BR-03a) carry over; nothing is re-matched.
	b2 := book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"), cheque2)
	_, _, err = testStore.FreezePopulation(context.Background(), re.tenantID, re.run.RunID, "freezer-1", newCorr(),
		withGL(b2, re.date, "EUR", glOf("10000", b2)), sc.bank)
	require.NoError(t, err)
	p := proofOf(t, re)
	require.Equal(t, domain.BalanceFail, p.Result, "the replaced run's approval must not explain the new run")
	require.Empty(t, p.OpenReconcilingItemIDs)

	item2, _, err := re.declare(t, cheque2.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	_, err = re.decide(t, item2.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	p = proofOf(t, re)
	require.Equal(t, domain.BalancePassWithApprovedExceptions, p.Result)
	require.Equal(t, []string{item2.ReconcilingItemID}, p.OpenReconcilingItemIDs, "counted once, not twice")
}

// Certifying an older day after a newer one: the item the newer day cleared
// was still open on the older day and still explains it.
func TestBalanceProof_ItemClearedByALaterDayStillExplainsAnEarlierDay(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)

	// 2 Dec is certified first: the cheque is presented and the item cleared.
	next := sc.nextDay(t, "2026-12-02")
	presented := lineIn("EUR", "-300")
	_, _, err = testStore.FreezePopulation(context.Background(), next.tenantID, next.run.RunID, "freezer-1", newCorr(),
		withGL(book(), next.date, "EUR", "13500"), bnk03Bank("EUR", "13800", presented))
	require.NoError(t, err)
	require.NoError(t, testStore.MatchStatementLine(next.ctx, next.tenantID, presented.LineID, cheque.JournalID, "matcher-1"))
	require.Equal(t, domain.BalancePass, proofOf(t, next).Result, "the presented cheque is no longer an open item on 2 Dec")
	require.NoError(t, next.certify())

	// 30 Nov, certified afterwards, still relies on it.
	p := proofOf(t, sc)
	require.Equal(t, domain.BalancePassWithApprovedExceptions, p.Result)
	require.Equal(t, []string{item.ReconcilingItemID}, p.OpenReconcilingItemIDs)
	require.NoError(t, sc.certify())
}

// A legacy (register) population has no statement balances: INDETERMINATE,
// and it cannot be certified; a run not yet frozen is NOT_EVALUATED.
func TestBalanceProof_LegacyIsIndeterminate_NotFrozenIsNotEvaluated(t *testing.T) {
	ctx := context.Background()
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2025-01-31"
	run := mustRun(t, tenantID, leID, acctID, date, "creator-1")

	p, err := testStore.GetBalanceProof(ctx, tenantID, run.RunID)
	require.NoError(t, err)
	require.Equal(t, domain.BalanceNotEvaluated, p.Result)

	line := seedLine(t, ctx, tenantID, leID, acctID, date)
	_, _, err = testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil)
	require.NoError(t, err)
	require.NoError(t, testStore.MatchStatementLine(ctx, tenantID, line.StatementLineID, uuid.New().String(), "matcher-1"))

	p, err = testStore.GetBalanceProof(ctx, tenantID, run.RunID)
	require.NoError(t, err)
	require.Equal(t, domain.BalanceIndeterminate, p.Result)
	require.Equal(t, domain.BalanceReasonNoStatementBalances, p.Reason)
	_, _, err = testStore.CertifyRun(ctx, tenantID, run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrBalanceNotProven)

	_, err = testStore.GetBalanceProof(ctx, tenantID, uuid.New().String())
	require.ErrorIs(t, err, domain.ErrRunNotFound)
}

// Cash in another currency on the same GL account can't be compared without
// FX: INDETERMINATE. A zero balance in another currency is no obstacle, and
// an account nobody posted to is a zero balance.
func TestBalanceProof_OtherCurrenciesAndEmptyLedger(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		balances map[string]string
		want     domain.BalanceResult
	}{
		"usd cash on the eur account": {map[string]string{"EUR": "0", "USD": "5"}, domain.BalanceIndeterminate},
		"zero usd":                    {map[string]string{"EUR": "0", "USD": "0"}, domain.BalancePass},
		"no postings at all":          {map[string]string{}, domain.BalancePass},
	} {
		t.Run(name, func(t *testing.T) {
			tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
			run := bnk03Run(t, tenantID, leID, acctID, date)
			b := emptyBook()
			b.Balance = &domain.BookBalance{AccountCode: "1000", AsOf: date, Balances: map[string]exact.Decimal{}, Watermark: "w", Source: "s"}
			for cur, v := range c.balances {
				b.Balance.Balances[cur] = exact.Must(v)
			}
			_, _, err := testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), b, bnk03Bank("EUR", "0"))
			require.NoError(t, err)
			p, err := testStore.GetBalanceProof(ctx, tenantID, run.RunID)
			require.NoError(t, err)
			require.Equal(t, c.want, p.Result)
			if c.want == domain.BalanceIndeterminate {
				require.Equal(t, domain.BalanceReasonBookOtherCurrency, p.Reason)
				require.Equal(t, map[string]string{"USD": "5"}, p.OtherBookBalances)
			}
		})
	}
}

// A BNK-03 freeze must carry the balance evidence; it can't be added later
// (populations are append-only), so without it nothing is frozen.
func TestBalanceProof_FreezeRequiresBalanceEvidence(t *testing.T) {
	ctx := context.Background()
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	run := bnk03Run(t, tenantID, leID, acctID, date)

	noBalance := emptyBook()
	_, _, err := testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), noBalance, bnk03Bank("EUR", "0"))
	require.ErrorIs(t, err, domain.ErrBalanceEvidenceRequired)

	noStatementBalances := bnk03Bank("EUR", "0")
	noStatementBalances.Currency = ""
	_, _, err = testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), withGL(emptyBook(), date, "EUR", "0"), noStatementBalances)
	require.ErrorIs(t, err, domain.ErrBalanceEvidenceRequired)

	_, _, err = testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), withGL(emptyBook(), "2026-11-29", "EUR", "0"), bnk03Bank("EUR", "0"))
	require.ErrorIs(t, err, domain.ErrBalanceEvidenceRequired, "a balance at another date is not this statement's")

	other := withGL(emptyBook(), date, "EUR", "0")
	other.Balance.AccountCode = "1100"
	_, _, err = testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), other, bnk03Bank("EUR", "0"))
	require.ErrorIs(t, err, domain.ErrCashAccountConflict)

	got, err := testStore.GetRun(ctx, tenantID, run.RunID)
	require.NoError(t, err)
	require.Nil(t, got.PopulationID, "nothing may be frozen")
}

func TestBalanceProof_DownMigrationRefusesWhileEvidenceExists(t *testing.T) {
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	freezeLines(t, tenantID, bnk03Run(t, tenantID, leID, acctID, date), "EUR", "1")
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(context.Background(), readMigrationFile(t, "000023_balance_proof.down.sql"))
	_, _ = conn.Exec(context.Background(), "ROLLBACK")
	require.ErrorContains(t, err, "refusing to roll back 000023")
}

func assertNotCertified(t *testing.T, sc *scenario) {
	t.Helper()
	got, err := testStore.GetRun(context.Background(), sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.NotEqual(t, domain.RunStatusCertified, got.Status)
}
