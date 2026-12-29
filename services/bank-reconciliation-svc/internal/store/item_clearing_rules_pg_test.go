//go:build integration

package store_test

// BR-17f, CTO directive D2: outstanding items. Strictly-later clearing, certified origins only, no post-certification
// amendment, no double counting, as-issued origin lineage. Service paths and the database backstop (raw SQL).

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// outstanding declares and approves a cheque item on sc and returns it.
func (sc *scenario) outstanding(t *testing.T) (*domain.ReconcilingItem, domain.BookItem) {
	t.Helper()
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	item, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	return item, cheque
}

func (sc *scenario) freezeWith(t *testing.T, glBalance, bankOpening string, lines ...domain.BankLine) {
	t.Helper()
	_, _, err := testStore.FreezePopulation(context.Background(), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(),
		withGL(book(), sc.date, "EUR", glBalance), bnk03Bank("EUR", bankOpening, lines...))
	require.NoError(t, err)
}

func itemStatus(t *testing.T, tenant, id string) string {
	t.Helper()
	var s string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT status FROM reconciling_items WHERE reconciling_item_id = $1 AND tenant_id = $2`, id, tenant).Scan(&s))
	return s
}

func rawClear(t *testing.T, itemID, byRun string) error {
	t.Helper()
	_, err := testPool.Exec(context.Background(), `UPDATE reconciling_items SET status = 'CLEARED', cleared_by_run_id = $2::uuid, cleared_at = now(),
		version = version + 1 WHERE reconciling_item_id = $1`, itemID, byRun)
	return err
}

// D2.1: only a strictly later run clears. An earlier-dated run that matches the journal certifies without clearing it.
func TestItemClearing_EarlierDatedRunDoesNotClear(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	item, cheque := sc.outstanding(t)
	require.NoError(t, sc.certify())

	prev := sc.nextDay(t, "2026-11-29")
	presented := lineIn("EUR", "-300")
	prev.freezeWith(t, "13500", "13800", presented)
	require.NoError(t, testStore.MatchStatementLine(prev.ctx, prev.tenantID, presented.LineID, cheque.JournalID, "matcher-1"))
	require.NoError(t, prev.certify(), "the earlier day itself certifies")

	require.Equal(t, "APPROVED", itemStatus(t, sc.tenantID, item.ReconcilingItemID), "an earlier-dated run never clears a later-declared item")
}

// D2.1 as the database's own rule: raw SQL cannot clear with a same-day, earlier-dated, other-account or dead run.
func TestItemClearing_DatabaseBackstop(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	item, _ := sc.outstanding(t)
	require.NoError(t, sc.certify())

	sameDay := sc.run.RunID
	err := rawClear(t, item.ReconcilingItemID, sameDay)
	require.ErrorContains(t, err, "evidence_insert_guard", "the declaring run itself is not strictly later")
	require.Equal(t, "APPROVED", itemStatus(t, sc.tenantID, item.ReconcilingItemID))

	earlier := sc.nextDay(t, "2026-11-29")
	require.ErrorContains(t, rawClear(t, item.ReconcilingItemID, earlier.run.RunID), "strictly after")

	otherAcct := mustRun(t, sc.tenantID, sc.leID, newAcct(), "2026-12-05", "creator-1")
	require.ErrorContains(t, rawClear(t, item.ReconcilingItemID, otherAcct.RunID), "same legal entity and bank account")

	superseded := sc.nextDay(t, "2026-12-06")
	_, err = testPool.Exec(context.Background(), `UPDATE reconciliation_runs SET status = 'FAILED' WHERE run_id = $1`, superseded.run.RunID)
	require.NoError(t, err)
	require.ErrorContains(t, rawClear(t, item.ReconcilingItemID, superseded.run.RunID), "FAILED")

	live := sc.nextDay(t, "2026-12-07")
	require.NoError(t, rawClear(t, item.ReconcilingItemID, live.run.RunID), "a live, strictly later run of the same account may clear")
}

// D2.2: an item is carried only from a CERTIFIED origin, and the manifest names the origin as issued.
func TestItemCarry_OnlyFromCertifiedOriginWithLineage(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	item, _ := sc.outstanding(t)

	next := sc.nextDay(t, "2026-12-02")
	next.freezeWith(t, "13500", "13800")

	proof, err := testStore.GetBalanceProof(context.Background(), next.tenantID, next.run.RunID)
	require.NoError(t, err)
	require.Zero(t, proof.OpenReconcilingItemCount, "the origin run is not certified: its approved item is not an input")
	require.Equal(t, domain.BalanceFail, proof.Result)

	require.NoError(t, sc.certify())
	proof, err = testStore.GetBalanceProof(context.Background(), next.tenantID, next.run.RunID)
	require.NoError(t, err)
	require.Equal(t, 1, proof.OpenReconcilingItemCount, "once the origin is certified it is carried")
	require.Equal(t, domain.BalancePassWithApprovedExceptions, proof.Result)

	require.NoError(t, next.certify())
	m, err := testStore.GetCertificateManifest(next.ctx, next.tenantID, next.run.RunID)
	require.NoError(t, err)
	doc := parseManifest(t, m.ManifestText)
	got := doc.arr("items")[0].(map[string]any)
	require.Equal(t, item.ReconcilingItemID, got["id"])
	origin, err := testStore.GetCertificateManifest(sc.ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, origin.CertificateID, got["origin_certificate_id"], "the certified predecessor, as issued")
	require.Equal(t, origin.ManifestSHA256, got["origin_manifest_sha256"])
}

// D2.3: certification refuses a pending item outright, and the database refuses to decide an item of a closed run.
func TestItemDecision_NoAmendmentAfterTheRunClosed(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	require.ErrorIs(t, sc.certify(), domain.ErrReconcilingItemsPending)

	_, err = testPool.Exec(context.Background(), `UPDATE reconciliation_runs SET status = 'SUPERSEDED' WHERE run_id = $1`, sc.run.RunID)
	require.NoError(t, err)
	_, err = testPool.Exec(context.Background(), `UPDATE reconciling_items SET status = 'APPROVED', decided_by_principal_id = 'x', decided_at = now(),
		version = version + 1 WHERE reconciling_item_id = $1`, item.ReconcilingItemID)
	require.ErrorContains(t, err, "evidence_insert_guard", "raw SQL cannot approve an item of a closed run")
	require.Equal(t, "PENDING_APPROVAL", itemStatus(t, sc.tenantID, item.ReconcilingItemID))
}

// D2.4: no double counting.
func TestItemDeclaration_NoDoubleCounting(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	item, _ := sc.outstanding(t)

	t.Run("a journal already explained by a live item of another run", func(t *testing.T) {
		other := sc.nextDay(t, "2026-12-02")
		other.freezeWith(t, "13500", "13800")
		var otherPop string
		require.NoError(t, testPool.QueryRow(context.Background(), `SELECT population_id::text FROM reconciliation_runs WHERE run_id = $1`, other.run.RunID).Scan(&otherPop))
		_, err := testPool.Exec(context.Background(), `INSERT INTO reconciling_items (tenant_id, legal_entity_id, bank_account_id, run_id, population_id,
			book_record_id, journal_id, amount, currency, transaction_date, category, expected_clearing_date, reason, evidence_refs,
			declared_by_principal_id, correlation_id)
			SELECT tenant_id, legal_entity_id, bank_account_id, $2::uuid, $3::uuid, $4, journal_id, amount, currency, transaction_date,
			       category, expected_clearing_date, reason, evidence_refs, declared_by_principal_id, $5
			FROM reconciling_items WHERE reconciling_item_id = $1`, item.ReconcilingItemID, other.run.RunID, otherPop, uuid.NewString(), uuid.NewString())
		require.ErrorContains(t, err, "evidence_insert_guard", "the same cheque cannot be explained twice by live items")
	})

	t.Run("a journal already matched to a bank line cannot be declared (raw SQL)", func(t *testing.T) {
		_, err := testPool.Exec(context.Background(), `INSERT INTO reconciling_items (tenant_id, legal_entity_id, bank_account_id, run_id, population_id,
			book_record_id, journal_id, amount, currency, transaction_date, category, expected_clearing_date, reason, evidence_refs,
			declared_by_principal_id, correlation_id)
			SELECT tenant_id, legal_entity_id, bank_account_id, run_id, population_id, $2, $3, amount, currency, transaction_date,
			       category, expected_clearing_date, reason, evidence_refs, declared_by_principal_id, $4
			FROM reconciling_items WHERE reconciling_item_id = $1`, item.ReconcilingItemID, uuid.NewString(), sc.j1, uuid.NewString())
		require.ErrorContains(t, err, "evidence_insert_guard")
	})
}

func TestItemClearingRulesMigration_RollbackAndReapply(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000036_item_clearing_rules.up.sql"), readMigrationFile(t, "000036_item_clearing_rules.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, readMigrationFile(t, "000046_item_clearing_currency.up.sql")) })
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })
	triggers := func() (n int) {
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('trg_guard_reconciling_item_rules', 'trg_guard_reconciling_item_no_double_count')`).Scan(&n))
		return
	}
	require.Equal(t, 2, triggers())
	_, err := testPool.Exec(ctx, down)
	require.NoError(t, err)
	require.Zero(t, triggers())
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "re-runnable")
	require.Equal(t, 2, triggers())
}
