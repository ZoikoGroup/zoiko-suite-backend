//go:build integration

package store_test

// BR-02c: reconciling items (ZS-CONTROL-001 §10 "Timing differences: identify
// as reconciling item with expected clearing date"; §14 "Outstanding items
// carry expected clearing date and age until cleared"; §20 "Clearance
// requires authoritative correction ... not manual status-only closure").
//
// Uses the worked example's scenario helpers from book_population_pg_test.go:
// bank +5,000 / -1,200 matched to j1 / j2; the books also hold cheque #4471.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// withCheque freezes the scenario with the cheque in the books and returns
// the cheque's frozen book item.
func (sc *scenario) withCheque(t *testing.T) domain.BookItem {
	t.Helper()
	cheque := bookItem(uuid.New().String(), "-300")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"), cheque))
	return cheque
}

func (sc *scenario) declare(t *testing.T, recordID, category, expected, by string) (*domain.ReconcilingItem, bool, error) {
	t.Helper()
	return testStore.DeclareReconcilingItem(context.Background(), sc.tenantID, sc.run.RunID, by, domain.DeclareReconcilingItemRequest{
		BookRecordID:         recordID,
		Category:             category,
		ExpectedClearingDate: expected,
		Reason:               "cheque #4471 to Globex, posted 30 Nov, not yet presented",
		EvidenceRefs:         []string{"doc:cheque-4471"},
		CorrelationID:        "corr-" + recordID,
	})
}

func (sc *scenario) decide(t *testing.T, itemID, by string, approve bool) (*domain.ReconcilingItem, error) {
	t.Helper()
	reason := ""
	if !approve {
		reason = "no cheque register entry supports this"
	}
	return testStore.DecideReconcilingItem(context.Background(), sc.tenantID, itemID, by, approve, reason)
}

// The point of BR-02c: an approved outstanding cheque is explained, so the run
// certifies, and the certificate says it relied on it.
func TestReconcilingItem_ApprovedOutstandingChequeLetsTheRunCertify(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)

	item, created, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.ReconcilingItemPendingApproval, item.Status)
	require.Equal(t, "-300", item.Amount.String(), "the amount comes from the frozen book item, never the caller")
	require.Equal(t, cheque.JournalID, item.JournalID)

	require.ErrorIs(t, sc.certify(), domain.ErrMaterialResidualBlocked, "a pending declaration explains nothing yet")

	item, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	require.Equal(t, domain.ReconcilingItemApproved, item.Status)

	cert, _, err := testStore.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.Equal(t, 1, cert.ApprovedReconcilingItemCount)
	require.Equal(t, "-300", cert.ApprovedReconcilingItemAmount.String())
}

// A rejected declaration leaves the item unresolved.
func TestReconcilingItem_RejectedStillBlocks(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	item, err = sc.decide(t, item.ReconcilingItemID, "controller-1", false)
	require.NoError(t, err)
	require.Equal(t, domain.ReconcilingItemRejected, item.Status)
	require.ErrorIs(t, sc.certify(), domain.ErrMaterialResidualBlocked)
}

// Maker-checker: the declarer can't approve, and can't certify the run.
func TestReconcilingItem_SegregationOfDuties(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)

	_, err = sc.decide(t, item.ReconcilingItemID, "preparer-1", true)
	require.ErrorIs(t, err, domain.ErrReconcilingItemSelfApproval)

	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	_, _, err = testStore.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "preparer-1", newCorr())
	require.ErrorIs(t, err, domain.ErrRunSelfCertificationForbidden, "the declarer prepared the run")
}

func TestReconcilingItem_DeclarationIsValidated(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)

	t.Run("category must match the sign", func(t *testing.T) {
		_, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryDepositInTransit, "2026-12-03", "preparer-1")
		require.ErrorIs(t, err, domain.ErrReconcilingItemInvalid)
	})
	t.Run("unknown category", func(t *testing.T) {
		_, _, err := sc.declare(t, cheque.RecordID, "BANK_ERROR", "2026-12-03", "preparer-1")
		require.ErrorIs(t, err, domain.ErrReconcilingItemInvalid)
	})
	t.Run("clearing date before the statement date", func(t *testing.T) {
		_, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-11-29", "preparer-1")
		require.ErrorIs(t, err, domain.ErrReconcilingItemInvalid)
	})
	t.Run("a matched book item is not a timing item", func(t *testing.T) {
		matched := sc.bookRecordFor(t, sc.j2)
		_, _, err := sc.declare(t, matched, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
		require.ErrorIs(t, err, domain.ErrReconcilingItemNotUnresolved)
	})
	t.Run("not in this run's population", func(t *testing.T) {
		_, _, err := sc.declare(t, uuid.New().String(), domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
		require.ErrorIs(t, err, domain.ErrReconcilingItemNotUnresolved)
	})
	t.Run("blank reason", func(t *testing.T) {
		_, _, err := testStore.DeclareReconcilingItem(context.Background(), sc.tenantID, sc.run.RunID, "preparer-1", domain.DeclareReconcilingItemRequest{
			BookRecordID: cheque.RecordID, Category: domain.ReconcilingCategoryOutstandingPayment,
			ExpectedClearingDate: "2026-12-03", Reason: "   ", CorrelationID: newCorr()})
		require.ErrorIs(t, err, domain.ErrReconcilingItemInvalid)
	})
}

// Retrying with the same correlation returns the original; a second, different
// declaration for the same book item is a conflict.
func TestReconcilingItem_DeclareIsIdempotent(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	first, created, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	require.True(t, created)
	again, created, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.ReconcilingItemID, again.ReconcilingItemID)

	_, _, err = testStore.DeclareReconcilingItem(context.Background(), sc.tenantID, sc.run.RunID, "preparer-2", domain.DeclareReconcilingItemRequest{
		BookRecordID: cheque.RecordID, Category: domain.ReconcilingCategoryOutstandingPayment,
		ExpectedClearingDate: "2026-12-05", Reason: "a different declaration", CorrelationID: newCorr()})
	require.ErrorIs(t, err, domain.ErrReconcilingItemExists)

	// Deciding twice: the second approval by the same principal returns the
	// same approved item; a conflicting decision is refused.
	_, err = sc.decide(t, first.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	again, err = sc.decide(t, first.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	require.Equal(t, domain.ReconcilingItemApproved, again.Status)
	_, err = sc.decide(t, first.ReconcilingItemID, "controller-2", false)
	require.ErrorIs(t, err, domain.ErrReconcilingItemInvalidTransition)
}

// Clearing is authoritative, never a status button: the cheque clears when a
// later run certifies a match of its journal to a bank line.
func TestReconcilingItem_ClearsWhenALaterRunCertifiesItsMatch(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	require.NoError(t, sc.certify())

	// 2 Dec: the cheque is presented. The bank line is matched to its journal.
	next := &scenario{tenantID: sc.tenantID, leID: sc.leID, acctID: sc.acctID, date: "2026-12-02", ctx: sc.ctx}
	next.run = mustRun(t, next.tenantID, next.leID, next.acctID, next.date, "creator-1")
	presented := seedLineInCurrency(t, next.tenantID, next.leID, next.acctID, next.date, "EUR", exact.Must("-300"))
	_, _, err = testStore.FreezePopulation(context.Background(), next.tenantID, next.run.RunID, "freezer-1", newCorr(), book(), nil)
	require.NoError(t, err)
	require.NoError(t, testStore.MatchStatementLine(next.ctx, next.tenantID, presented.StatementLineID, cheque.JournalID, "matcher-1"))

	got, err := testStore.GetReconcilingItem(context.Background(), sc.tenantID, item.ReconcilingItemID)
	require.NoError(t, err)
	require.Equal(t, domain.ReconcilingItemApproved, got.Status, "a match alone doesn't clear it; certification does")

	require.NoError(t, next.certify())
	got, err = testStore.GetReconcilingItem(context.Background(), sc.tenantID, item.ReconcilingItemID)
	require.NoError(t, err)
	require.Equal(t, domain.ReconcilingItemCleared, got.Status)
	require.NotNil(t, got.ClearedByRunID)
	require.Equal(t, next.run.RunID, *got.ClearedByRunID)

	var transitions int
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM reconciling_item_transitions WHERE reconciling_item_id = $1`, item.ReconcilingItemID).Scan(&transitions))
	require.Equal(t, 3, transitions, "declared, approved, cleared")
}

// Outstanding items per bank account, for aging and for BR-02b.
func TestReconcilingItem_ListByBankAccountAndStatus(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)

	open, err := testStore.ListReconcilingItems(context.Background(), sc.tenantID, domain.ReconcilingItemFilter{
		BankAccountID: sc.acctID, Status: domain.ReconcilingItemApproved, Limit: 50})
	require.NoError(t, err)
	require.Len(t, open, 1)
	require.Equal(t, item.ReconcilingItemID, open[0].ReconcilingItemID)

	byRun, err := testStore.ListReconcilingItems(context.Background(), sc.tenantID, domain.ReconcilingItemFilter{RunID: sc.run.RunID, Limit: 50})
	require.NoError(t, err)
	require.Len(t, byRun, 1)
}

// The declared facts are immutable evidence; items and history are never deleted.
func TestReconcilingItem_EvidenceIsImmutable(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	ctx := context.Background()

	_, err = testPool.Exec(ctx, `UPDATE reconciling_items SET amount = 0 WHERE reconciling_item_id = $1`, item.ReconcilingItemID)
	require.ErrorContains(t, err, "immutable")
	_, err = testPool.Exec(ctx, `DELETE FROM reconciling_items WHERE reconciling_item_id = $1`, item.ReconcilingItemID)
	require.ErrorContains(t, err, "never deleted")
	_, err = testPool.Exec(ctx, `DELETE FROM reconciling_item_transitions WHERE reconciling_item_id = $1`, item.ReconcilingItemID)
	require.ErrorContains(t, err, "append-only")
}

func TestReconcilingItem_DownMigrationRefusesWhileItemsExist(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	_, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(context.Background(), readMigrationFile(t, "000020_reconciling_items.down.sql"))
	_, _ = conn.Exec(context.Background(), "ROLLBACK")
	require.ErrorContains(t, err, "refusing to drop reconciling items")
}

// bookRecordFor returns the frozen book record id of a journal in this run.
func (sc *scenario) bookRecordFor(t *testing.T, journalID string) string {
	t.Helper()
	var id string
	require.NoError(t, testPool.QueryRow(context.Background(), `
		SELECT b.record_id FROM reconciliation_book_population_lines b
		JOIN reconciliation_runs r ON r.population_id = b.population_id
		WHERE r.run_id = $1 AND b.journal_id = $2`, sc.run.RunID, journalID).Scan(&id))
	return id
}
