//go:build integration

package store_test

// BR-17b (migration 000027): at most one LIVE run per account and statement date. A run is live unless it is
// SUPERSEDED or FAILED. Before this, StartRun ignored a CERTIFIED run and started a second one beside it,
// SupersedeRun inserted the successor before retiring the old run, and two concurrent StartRun calls could
// both pass the application's check. The tests attack the rule three ways: raw SQL as the runtime role (any
// writer), the real StartRun/SupersedeRun under concurrency, and the migration itself (pre-flight, rollback).

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

const liveRunIndex = "uq_reconciliation_runs_live"

func requireLiveRunConflict(t *testing.T, err error, msg string) {
	t.Helper()
	var pe *pgconn.PgError
	require.True(t, errors.As(err, &pe), "%s: expected a database error, got %v", msg, err)
	require.Equal(t, "23505", pe.Code, msg)
	require.Equal(t, liveRunIndex, pe.ConstraintName, msg)
}

func liveRunCount(t *testing.T, tenant, acct, date string) int {
	t.Helper()
	var n int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM reconciliation_runs
		WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3::date AND status NOT IN ('SUPERSEDED','FAILED')`,
		tenant, acct, date).Scan(&n))
	return n
}

func startReq(tenant, entity, acct, date, corr string) domain.StartRunRequest {
	return domain.StartRunRequest{TenantID: tenant, LegalEntityID: entity, BankAccountID: acct, StatementDate: date, CorrelationID: corr}
}

// Raw SQL as the runtime role: the index, not the Go code, refuses the second live run.
func TestOneLiveRun_RawSQLAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := uuid.NewString(), uuid.NewString(), uuid.NewString()
	insert := func(tx pgx.Tx, tenantID, account, date, status string) error {
		_, err := tx.Exec(ctx, `INSERT INTO reconciliation_runs (tenant_id, legal_entity_id, bank_account_id, statement_date, status, created_by_principal_id)
			VALUES ($1,$2,$3,$4::date,$5,'preparer-1')`, tenantID, entity, account, date, status)
		return err
	}
	seedRun(t, tenant, entity, acct, "2026-11-30", "RUNNING", nil, nil)

	for _, status := range []string{"DRAFT", "RUNNING", "EXCEPTIONS_OPEN", "REPERFORMED", "READY_FOR_CERTIFICATION", "CERTIFIED"} {
		t.Run("refused: a second "+status+" run", func(t *testing.T) {
			requireLiveRunConflict(t, asApp(t, tenant, func(tx pgx.Tx) error { return insert(tx, tenant, acct, "2026-11-30", status) }), status)
		})
	}
	for _, status := range []string{"SUPERSEDED", "FAILED"} {
		t.Run("allowed: a "+status+" run beside the live one", func(t *testing.T) {
			require.NoError(t, asApp(t, tenant, func(tx pgx.Tx) error { return insert(tx, tenant, acct, "2026-11-30", status) }))
		})
	}
	t.Run("allowed: another date, another account", func(t *testing.T) {
		require.NoError(t, asApp(t, tenant, func(tx pgx.Tx) error { return insert(tx, tenant, acct, "2026-12-01", "RUNNING") }))
		require.NoError(t, asApp(t, tenant, func(tx pgx.Tx) error { return insert(tx, tenant, uuid.NewString(), "2026-11-30", "RUNNING") }))
	})
	t.Run("a live run with another tenant's identity is not a conflict", func(t *testing.T) {
		other := uuid.NewString()
		require.NoError(t, asApp(t, other, func(tx pgx.Tx) error { return insert(tx, other, acct, "2026-11-30", "RUNNING") }))
	})
	t.Run("retiring a run frees the day", func(t *testing.T) {
		tn, ac := uuid.NewString(), uuid.NewString()
		first := seedRun(t, tn, entity, ac, "2026-11-30", "CERTIFIED", nil, nil)
		requireLiveRunConflict(t, asApp(t, tn, func(tx pgx.Tx) error { return insert(tx, tn, ac, "2026-11-30", "DRAFT") }), "a CERTIFIED run blocks a new one")
		require.NoError(t, asApp(t, tn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET status = 'SUPERSEDED' WHERE run_id = $1`, first); err != nil {
				return err
			}
			return insert(tx, tn, ac, "2026-11-30", "DRAFT")
		}), "retire first, then the successor, in one transaction")
	})
}

// Mutation check: without the index a second live run is insertable, so the refusals above come from it.
func TestOneLiveRun_MutationCheck(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedRun(t, tenant, entity, acct, "2026-11-30", "CERTIFIED", nil, nil)
	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `DROP INDEX `+liveRunIndex)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO reconciliation_runs (tenant_id, legal_entity_id, bank_account_id, statement_date, status, created_by_principal_id)
		VALUES ($1,$2,$3,'2026-11-30','DRAFT','preparer-1')`, tenant, entity, acct)
	require.NoError(t, err, "without the index a CERTIFIED day takes a second run")
}

func TestStartRun_ACertifiedDayIsNotRestarted(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := newTenant(), newLE(), newAcct()
	first, created, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c1"), "preparer-1")
	require.NoError(t, err)
	require.True(t, created)
	testPool.Exec(ctx, `UPDATE reconciliation_runs SET status = 'CERTIFIED', certified_by_principal_id = 'x', certified_at = now() WHERE run_id = $1`, first.RunID)

	_, _, err = testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c2"), "preparer-1")
	require.ErrorIs(t, err, domain.ErrRunAlreadyExists)
	require.Contains(t, err.Error(), "CERTIFIED", "the caller is told why, and that superseding is the way")
	require.Contains(t, err.Error(), first.RunID)

	// The original request, retried, still gets its own run back.
	again, created, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c1"), "preparer-1")
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.RunID, again.RunID)

	// Another entity is never handed this entity's run, even on the same correlation.
	_, _, err = testStore.StartRun(ctx, tenant, startReq(tenant, newLE(), acct, "2026-11-30", "c1"), "preparer-1")
	require.ErrorIs(t, err, domain.ErrEntityScopeMismatch)
	require.Equal(t, 1, liveRunCount(t, tenant, acct, "2026-11-30"))
}

func TestStartRun_ConcurrentCallsMakeExactlyOneRun(t *testing.T) {
	const n = 20
	ctx := context.Background()

	t.Run("different correlations: one run, the rest conflict", func(t *testing.T) {
		tenant, entity, acct := newTenant(), newLE(), newAcct()
		var wg sync.WaitGroup
		errs := make([]error, n)
		created := make([]bool, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, created[i], errs[i] = testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", uuid.NewString()), "preparer-1")
			}()
		}
		wg.Wait()
		ok, conflicts := 0, 0
		for i := range errs {
			switch {
			case errs[i] == nil && created[i]:
				ok++
			case errors.Is(errs[i], domain.ErrRunAlreadyExists):
				conflicts++
			default:
				t.Fatalf("call %d: unexpected result created=%v err=%v", i, created[i], errs[i])
			}
		}
		require.Equal(t, 1, ok)
		require.Equal(t, n-1, conflicts)
		require.Equal(t, 1, liveRunCount(t, tenant, acct, "2026-11-30"))
	})

	t.Run("one correlation (a retry storm): every caller gets the same run", func(t *testing.T) {
		tenant, entity, acct := newTenant(), newLE(), newAcct()
		corr := uuid.NewString()
		var wg sync.WaitGroup
		ids := make([]string, n)
		createdCount := make(chan bool, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				run, created, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", corr), "preparer-1")
				if err != nil {
					t.Errorf("call %d: %v", i, err)
					return
				}
				ids[i] = run.RunID
				createdCount <- created
			}()
		}
		wg.Wait()
		close(createdCount)
		made := 0
		for c := range createdCount {
			if c {
				made++
			}
		}
		require.Equal(t, 1, made, "exactly one call created the run; the rest were idempotent retries")
		for _, id := range ids {
			require.Equal(t, ids[0], id)
		}
		require.Equal(t, 1, liveRunCount(t, tenant, acct, "2026-11-30"))
	})
}

func TestSupersedeRun_RetiresFirstAndLeavesOneLiveRun(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := newTenant(), newLE(), newAcct()
	first, _, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c1"), "preparer-1")
	require.NoError(t, err)

	next, err := testStore.SupersedeRun(ctx, tenant, first.RunID, "reperformer-1", "c-sup")
	require.NoError(t, err)
	require.Equal(t, 1, liveRunCount(t, tenant, acct, "2026-11-30"))
	old, err := testStore.GetRun(ctx, tenant, first.RunID)
	require.NoError(t, err)
	require.Equal(t, domain.RunStatusSuperseded, old.Status)
	require.NotNil(t, old.SupersededByRunID)
	require.Equal(t, next.RunID, *old.SupersededByRunID)
	require.NotNil(t, next.PriorRunID)
	require.Equal(t, first.RunID, *next.PriorRunID)

	t.Run("a retry with the same correlation returns the same successor and writes nothing", func(t *testing.T) {
		before := outboxEventCount(t, ctx, tenant, first.RunID, "reconciliation.run.superseded")
		again, err := testStore.SupersedeRun(ctx, tenant, first.RunID, "reperformer-1", "c-sup")
		require.NoError(t, err)
		require.Equal(t, next.RunID, again.RunID)
		require.Equal(t, before, outboxEventCount(t, ctx, tenant, first.RunID, "reconciliation.run.superseded"))
	})
	t.Run("a different correlation on a superseded run is refused", func(t *testing.T) {
		_, err := testStore.SupersedeRun(ctx, tenant, first.RunID, "reperformer-1", "c-other")
		require.ErrorIs(t, err, domain.ErrRunSuperseded)
	})
	t.Run("the day can't be started beside the successor", func(t *testing.T) {
		_, _, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c-new"), "preparer-1")
		require.ErrorIs(t, err, domain.ErrRunAlreadyExists)
	})
	t.Run("a FAILED run has nothing to supersede", func(t *testing.T) {
		failed := seedRun(t, tenant, entity, newAcct(), "2026-11-30", "FAILED", nil, nil)
		_, err := testStore.SupersedeRun(ctx, tenant, failed, "reperformer-1", "c-f")
		require.ErrorIs(t, err, domain.ErrRunInvalidTransition)
	})
	t.Run("an unknown run", func(t *testing.T) {
		_, err := testStore.SupersedeRun(ctx, tenant, uuid.NewString(), "reperformer-1", "c-u")
		require.ErrorIs(t, err, domain.ErrRunNotFound)
	})
}

func TestSupersedeRun_ConcurrentCallsMakeExactlyOneSuccessor(t *testing.T) {
	const n = 12
	ctx := context.Background()
	tenant, entity, acct := newTenant(), newLE(), newAcct()
	first, _, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c1"), "preparer-1")
	require.NoError(t, err)

	var wg sync.WaitGroup
	errs := make([]error, n)
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := testStore.SupersedeRun(ctx, tenant, first.RunID, "reperformer-1", uuid.NewString())
			errs[i] = err
			if r != nil {
				ids[i] = r.RunID
			}
		}()
	}
	wg.Wait()
	won := 0
	for i := range errs {
		switch {
		case errs[i] == nil:
			won++
		case errors.Is(errs[i], domain.ErrRunSuperseded):
		default:
			t.Fatalf("call %d: %v", i, errs[i])
		}
	}
	require.Equal(t, 1, won, "one caller supersedes; the others see it already superseded")
	require.Equal(t, 1, liveRunCount(t, tenant, acct, "2026-11-30"))
	var successors int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_runs WHERE prior_run_id = $1`, first.RunID).Scan(&successors))
	require.Equal(t, 1, successors)
}

// A mixed storm of StartRun and SupersedeRun on one day never leaves more than one live run, and never an
// error that is neither a conflict nor a superseded run.
func TestRunLifecycle_MixedStormKeepsOneLiveRun(t *testing.T) {
	ctx := context.Background()
	tenant, entity, acct := newTenant(), newLE(), newAcct()
	first, _, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c1"), "preparer-1")
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if i%2 == 0 {
				_, _, err = testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", uuid.NewString()), "preparer-1")
			} else {
				_, err = testStore.SupersedeRun(ctx, tenant, first.RunID, "reperformer-1", uuid.NewString())
			}
			if err != nil && !errors.Is(err, domain.ErrRunAlreadyExists) && !errors.Is(err, domain.ErrRunSuperseded) {
				t.Errorf("call %d: unexpected error %v", i, err)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, 1, liveRunCount(t, tenant, acct, "2026-11-30"))
}

// The migration's pre-flight names duplicates and changes nothing; once they are resolved it applies; the
// down migration removes only the index; and applying it twice is harmless.
func TestOneLiveRun_MigrationPreflightRollbackAndReapply(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000027_one_live_run_per_account_day.up.sql"), readMigrationFile(t, "000027_one_live_run_per_account_day.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })

	_, err := testPool.Exec(ctx, down)
	require.NoError(t, err, "the down migration runs cleanly")
	var exists bool
	require.NoError(t, testPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = $1)`, liveRunIndex).Scan(&exists))
	require.False(t, exists)

	// With the index gone the old defect returns: a CERTIFIED day and a second live run.
	tenant, entity, acct := uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedRun(t, tenant, entity, acct, "2026-11-30", "CERTIFIED", nil, nil)
	dup := seedRun(t, tenant, entity, acct, "2026-11-30", "DRAFT", nil, nil)
	var before int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_runs WHERE tenant_id = $1`, tenant).Scan(&before))

	_, err = testPool.Exec(ctx, up)
	require.Error(t, err, "the pre-flight must stop the migration")
	require.Contains(t, err.Error(), "cannot enforce one live reconciliation run per account-day")
	require.Contains(t, err.Error(), acct, "and name an offender")
	require.Contains(t, err.Error(), "br17b-one-live-run.md")
	var after int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_runs WHERE tenant_id = $1`, tenant).Scan(&after))
	require.Equal(t, before, after, "the pre-flight changes no data")
	require.NoError(t, testPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = $1)`, liveRunIndex).Scan(&exists))
	require.False(t, exists, "and creates no index")

	// A person resolves the duplicate, then the migration applies, and applying it again is harmless.
	_, err = testPool.Exec(ctx, `UPDATE reconciliation_runs SET status = 'FAILED' WHERE run_id = $1`, dup)
	require.NoError(t, err)
	// every other duplicate in the shared test database must be resolved too (earlier tests of this package
	// leave none, because the index was in force; the rollback test above is the only source)
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "re-runnable")
	require.NoError(t, testPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = $1)`, liveRunIndex).Scan(&exists))
	require.True(t, exists)
	requireLiveRunConflict(t, asApp(t, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO reconciliation_runs (tenant_id, legal_entity_id, bank_account_id, statement_date, status, created_by_principal_id)
			VALUES ($1,$2,$3,'2026-11-30','DRAFT','p')`, tenant, entity, acct)
		return err
	}), "enforced again")
}
