//go:build integration

package store_test

// BR-17f, CTO directive D2.2 "do not silently skip missing runs", and D2.1's currency scope.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

func chainStore() *store.PgStore {
	return store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithPredecessorChain(true))
}

func (sc *scenario) certifyWith(st *store.PgStore) error {
	_, _, err := st.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	return err
}

// originWithItem: a certified origin day (2026-11-30) with an approved outstanding item.
func originWithItem(t *testing.T) *scenario {
	t.Helper()
	sc := newScenario(t, 0, "0", "0")
	sc.outstanding(t)
	require.NoError(t, sc.certify())
	return sc
}

func TestPredecessorChain_AnUncertifiedDayInTheGapRefusesTheCarry(t *testing.T) {
	sc := originWithItem(t)
	gap := sc.nextDay(t, "2026-12-01") // started, never certified
	_ = gap
	last := sc.nextDay(t, "2026-12-02")
	last.freezeWith(t, "13500", "13800")

	err := last.certifyWith(chainStore())
	require.ErrorIs(t, err, domain.ErrPredecessorChainIncomplete)
	require.ErrorContains(t, err, "2026-12-01")
	require.ErrorContains(t, err, "2026-11-30", "names where the item came from")

	// the option is off by default: the same run certifies, exactly as before
	require.NoError(t, last.certify())
}

func TestPredecessorChain_ACertifiedGapDayCompletesIt(t *testing.T) {
	sc := originWithItem(t)
	mid := sc.nextDay(t, "2026-12-01")
	mid.freezeWith(t, "13500", "13800")
	require.NoError(t, mid.certifyWith(chainStore()), "the first day after the origin has no gap")
	last := sc.nextDay(t, "2026-12-02")
	last.freezeWith(t, "13500", "13800")
	require.NoError(t, last.certifyWith(chainStore()))
}

func TestPredecessorChain_AStatementWithNoRunIsAGap(t *testing.T) {
	sc := originWithItem(t)
	_, err := testPool.Exec(context.Background(), `INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
		amount, currency_code, bank_reference, status, correlation_id) VALUES ($1,$2,$3,$4,'2026-12-01',10,'EUR','R1','UNMATCHED','c')`,
		uuid.NewString(), sc.tenantID, sc.leID, sc.acctID)
	require.NoError(t, err)
	last := sc.nextDay(t, "2026-12-02")
	last.freezeWith(t, "13500", "13800")
	require.ErrorIs(t, last.certifyWith(chainStore()), domain.ErrPredecessorChainIncomplete)
}

func TestPredecessorChain_OnlyBetweenTheOriginAndTheRunCounts(t *testing.T) {
	sc := originWithItem(t)
	_ = sc.nextDay(t, "2026-11-29")                                            // uncertified, but BEFORE the origin
	_ = sc.nextDay(t, "2026-12-03")                                            // uncertified, but AFTER the run
	_ = mustRun(t, sc.tenantID, sc.leID, newAcct(), "2026-12-01", "creator-1") // another account's gap is not this one's
	last := sc.nextDay(t, "2026-12-02")
	last.freezeWith(t, "13500", "13800")
	require.NoError(t, last.certifyWith(chainStore()))

}

func TestPredecessorChain_NothingCarriedNothingJudged(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	require.NoError(t, sc.certify())
	_ = sc.nextDay(t, "2026-12-01") // a gap, but the next run carries nothing
	last := sc.nextDay(t, "2026-12-02")
	last.freezeWith(t, "13800", "13800")
	require.NoError(t, last.certifyWith(chainStore()))
}

// D2.1 currency: the database refuses to clear an item from a run whose statement is in another currency.
func TestItemClearing_CurrencyScope(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	item, _ := sc.outstanding(t)
	require.NoError(t, sc.certify())

	usd := sc.nextDay(t, "2026-12-05")
	_, _, err := testStore.FreezePopulation(context.Background(), usd.tenantID, usd.run.RunID, "freezer-1", newCorr(),
		withGL(book(), usd.date, "USD", "100"), bnk03Bank("USD", "100"))
	require.NoError(t, err)
	require.ErrorContains(t, rawClear(t, item.ReconcilingItemID, usd.run.RunID), "same currency")
	require.Equal(t, "APPROVED", itemStatus(t, sc.tenantID, item.ReconcilingItemID))

	eur := sc.nextDay(t, "2026-12-06")
	eur.freezeWith(t, "13500", "13800")
	require.NoError(t, rawClear(t, item.ReconcilingItemID, eur.run.RunID), "same currency, strictly later: allowed")
}
