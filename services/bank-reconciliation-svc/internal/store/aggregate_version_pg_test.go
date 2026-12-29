//go:build integration

package store_test

// BR-13 (migration 000032): expected-version concurrency on the aggregates a certification depends on (ZS-API-001
// A-08 and §10). The database advances the version; the store compares the caller's expected version under the row
// lock and answers ErrStaleVersion. A replay of an already-done command must still return the original result, so
// the check comes after that path. A caller that supplies no expected version is unchecked (internal flows).

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func withVersion(v int64) context.Context {
	return domain.WithExpectedVersion(context.Background(), v)
}

func runVersion(t *testing.T, tenant, run string) int64 {
	t.Helper()
	r, err := testStore.GetRun(context.Background(), tenant, run)
	require.NoError(t, err)
	require.Positive(t, r.Version)
	return r.Version
}

// ── the version is the database's ────────────────────────────────────────────

func TestAggregateVersion_AdvancedByTheDatabaseOnly(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := newTenant(), newLE(), newAcct()
	run := seedRun(t, tenant, entity, acct, "2026-11-30", "DRAFT", nil, nil)
	v := runVersion(t, tenant, run)
	require.EqualValues(t, 1, v, "a new run starts at 1")

	t.Run("a real change adds one", func(t *testing.T) {
		_, err := testPool.Exec(ctx, `UPDATE reconciliation_runs SET status = 'RUNNING' WHERE run_id = $1`, run)
		require.NoError(t, err)
		require.EqualValues(t, 2, runVersion(t, tenant, run))
	})
	t.Run("a write that changes nothing (or only updated_at) adds nothing", func(t *testing.T) {
		_, err := testPool.Exec(ctx, `UPDATE reconciliation_runs SET status = 'RUNNING', updated_at = now() WHERE run_id = $1`, run)
		require.NoError(t, err)
		require.EqualValues(t, 2, runVersion(t, tenant, run))
	})
	t.Run("a caller cannot set it, as the runtime role either", func(t *testing.T) {
		require.NoError(t, asApp(t, tenant, func(tx pgx.Tx) error {
			var v int64
			if err := tx.QueryRow(ctx, `UPDATE reconciliation_runs SET version = 99 WHERE run_id = $1 RETURNING version`, run).Scan(&v); err != nil {
				return err
			}
			require.EqualValues(t, 2, v, "a version-only update leaves it where it was")
			if err := tx.QueryRow(ctx, `UPDATE reconciliation_runs SET version = 99, status = 'EXCEPTIONS_OPEN' WHERE run_id = $1 RETURNING version`, run).Scan(&v); err != nil {
				return err
			}
			require.EqualValues(t, 3, v, "a change moves it by one whatever the caller wrote")
			return nil
		}))
	})
}

func TestAggregateVersion_GroupAdvancesOnEveryDecision(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g := e.proposed(t, e.receipt, e.j1, "5000")
	got, err := e.st.GetMatchGroup(e.ctx, e.tenant, g.MatchGroupID)
	require.NoError(t, err)
	v0 := got.Version
	require.Positive(t, v0)
	_, err = e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	got, _ = e.st.GetMatchGroup(e.ctx, e.tenant, g.MatchGroupID)
	require.Greater(t, got.Version, v0)
	v1 := got.Version
	_, err = e.st.ReverseMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "reverser-1", "wrong")
	require.NoError(t, err)
	got, _ = e.st.GetMatchGroup(e.ctx, e.tenant, g.MatchGroupID)
	require.Greater(t, got.Version, v1)
}

// ── each protected command ───────────────────────────────────────────────────

func TestExpectedVersion_Certify(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	v := runVersion(t, sc.tenantID, sc.run.RunID)

	_, _, err := testStore.CertifyRun(withVersion(v-1), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrStaleVersion)
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates WHERE run_id = $1`, sc.run.RunID).Scan(&n))
	require.Zero(t, n, "a stale certify writes nothing")
	_, _, err = testStore.CertifyRun(withVersion(v+1), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrStaleVersion, "a version from the future is not current either")

	corr := newCorr()
	cert, created, err := testStore.CertifyRun(withVersion(v), sc.tenantID, sc.run.RunID, "certifier-1", corr)
	require.NoError(t, err)
	require.True(t, created)

	t.Run("a retry whose version has since moved still gets the certificate", func(t *testing.T) {
		again, created, err := testStore.CertifyRun(withVersion(v), sc.tenantID, sc.run.RunID, "certifier-1", corr)
		require.NoError(t, err)
		require.False(t, created)
		require.Equal(t, cert.CertificateID, again.CertificateID)
		require.Greater(t, runVersion(t, sc.tenantID, sc.run.RunID), v, "the certification itself moved the version")
	})
	t.Run("no expected version means no check", func(t *testing.T) {
		_, created, err := testStore.CertifyRun(ctx, sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
		require.NoError(t, err)
		require.False(t, created)
	})
}

func TestExpectedVersion_CertifyRaceYieldsOneCertificate(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	v := runVersion(t, sc.tenantID, sc.run.RunID)

	var wg sync.WaitGroup
	res := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := testStore.CertifyRun(withVersion(v), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
			res <- err
		}()
	}
	wg.Wait()
	close(res)
	for err := range res {
		require.NoError(t, err, "every racer read the same version; the later ones get the first one's certificate back")
	}
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates WHERE run_id = $1`, sc.run.RunID).Scan(&n))
	require.Equal(t, 1, n)
}

func TestExpectedVersion_Supersede(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := newTenant(), newLE(), newAcct()
	first, _, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c1"), "preparer-1")
	require.NoError(t, err)
	v := runVersion(t, tenant, first.RunID)

	_, err = testStore.SupersedeRun(withVersion(v+4), tenant, first.RunID, "reperformer-1", "c-sup")
	require.ErrorIs(t, err, domain.ErrStaleVersion)
	require.Equal(t, 1, liveRunCount(t, tenant, acct, "2026-11-30"), "nothing was retired")
	next, err := testStore.SupersedeRun(withVersion(v), tenant, first.RunID, "reperformer-1", "c-sup")
	require.NoError(t, err)
	again, err := testStore.SupersedeRun(withVersion(v), tenant, first.RunID, "reperformer-1", "c-sup")
	require.NoError(t, err, "a replay returns the successor even though the version moved")
	require.Equal(t, next.RunID, again.RunID)
}

func TestExpectedVersion_BindPolicy(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	other := mustPolicy(t, sc.tenantID, sc.leID, 0, exact.Must("0"), exact.Must("0"), "EUR")
	v := runVersion(t, sc.tenantID, sc.run.RunID)
	_, err := testStore.BindPolicy(withVersion(v-1), sc.tenantID, sc.run.RunID, other.PolicyID)
	require.ErrorIs(t, err, domain.ErrStaleVersion)
	run, err := testStore.BindPolicy(withVersion(v), sc.tenantID, sc.run.RunID, other.PolicyID)
	require.NoError(t, err)
	require.Greater(t, run.Version, v)
}

func TestExpectedVersion_Freeze(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	b := book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"))
	b = withGL(b, sc.date, "EUR", glOf("10000", b))
	sc.bank = bnk03Bank("EUR", "10000", lineIn("EUR", "5000"), lineIn("EUR", "-1200"))
	v := runVersion(t, sc.tenantID, sc.run.RunID)

	_, _, err := testStore.FreezePopulation(withVersion(v-1), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), b, sc.bank)
	require.ErrorIs(t, err, domain.ErrStaleVersion)
	run, _ := testStore.GetRun(ctx, sc.tenantID, sc.run.RunID)
	require.Nil(t, run.PopulationID, "a stale freeze froze nothing")

	pop, created, err := testStore.FreezePopulation(withVersion(v), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), b, sc.bank)
	require.NoError(t, err)
	require.True(t, created)
	again, created, err := testStore.FreezePopulation(withVersion(v), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), b, sc.bank)
	require.NoError(t, err, "a retry with the old version returns the existing population")
	require.False(t, created)
	require.Equal(t, pop.PopulationID, again.PopulationID)
}

func TestExpectedVersion_GroupDecision(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g := e.proposed(t, e.receipt, e.j1, "5000")
	cur, err := e.st.GetMatchGroup(e.ctx, e.tenant, g.MatchGroupID)
	require.NoError(t, err)

	_, err = e.st.ConfirmMatchGroup(domain.WithExpectedVersion(e.ctx, cur.Version-1), e.tenant, g.MatchGroupID, "checker-1")
	require.ErrorIs(t, err, domain.ErrStaleVersion)
	require.Equal(t, "PROPOSED", groupStatus(t, g.MatchGroupID), "a stale approval decided nothing")
	require.Equal(t, "PENDING_CONFIRMATION", e.lineStatus(e.receipt.LineID))

	_, err = e.st.ConfirmMatchGroup(domain.WithExpectedVersion(e.ctx, cur.Version), e.tenant, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	// A second reviewer who read the same version is told it changed, not that the transition is invalid.
	_, err = e.st.RejectMatchGroup(domain.WithExpectedVersion(e.ctx, cur.Version), e.tenant, g.MatchGroupID, "checker-2", "too late")
	require.ErrorIs(t, err, domain.ErrStaleVersion)
}

func TestExpectedVersion_ItemDecision(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	v := int64(item.Version)

	_, err = testStore.DecideReconcilingItem(withVersion(v+1), sc.tenantID, item.ReconcilingItemID, "controller-1", true, "")
	require.ErrorIs(t, err, domain.ErrStaleVersion)
	got, err := testStore.GetReconcilingItem(context.Background(), sc.tenantID, item.ReconcilingItemID)
	require.NoError(t, err)
	require.Equal(t, domain.ReconcilingItemPendingApproval, got.Status)

	approved, err := testStore.DecideReconcilingItem(withVersion(v), sc.tenantID, item.ReconcilingItemID, "controller-1", true, "")
	require.NoError(t, err)
	require.Greater(t, int64(approved.Version), v)
	again, err := testStore.DecideReconcilingItem(withVersion(v), sc.tenantID, item.ReconcilingItemID, "controller-1", true, "")
	require.NoError(t, err, "the same approver repeating the same decision is an idempotent replay")
	require.Equal(t, approved.ReconcilingItemID, again.ReconcilingItemID)
	_, err = testStore.DecideReconcilingItem(withVersion(v), sc.tenantID, item.ReconcilingItemID, "controller-2", false, "late reject")
	require.ErrorIs(t, err, domain.ErrStaleVersion, "a reviewer who read the old version is refused")
}

// ── the migration ────────────────────────────────────────────────────────────

func TestAggregateVersionMigration_RollbackAndReapply(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000032_aggregate_versions.up.sql"), readMigrationFile(t, "000032_aggregate_versions.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })
	cols := func() (n int) {
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND column_name = 'version'
			AND table_name IN ('reconciliation_runs', 'bank_match_groups')`).Scan(&n))
		return
	}
	require.Equal(t, 2, cols())
	tenant := uuid.NewString()
	run := seedRun(t, tenant, uuid.NewString(), uuid.NewString(), "2026-11-30", "DRAFT", nil, nil)

	_, err := testPool.Exec(ctx, down)
	require.NoError(t, err, "the down migration runs cleanly")
	require.Zero(t, cols())
	var status string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT status FROM reconciliation_runs WHERE run_id = $1`, run).Scan(&status))
	require.Equal(t, "DRAFT", status, "no other data was touched")

	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "the up migration applies again")
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "and is re-runnable")
	require.Equal(t, 2, cols())
	require.EqualValues(t, 1, runVersion(t, tenant, run), "existing rows start at version 1")
}
