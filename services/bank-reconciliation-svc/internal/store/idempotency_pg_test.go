//go:build integration

package store_test

// BR-13 (migration 000033): the durable Idempotency-Key record (ZS-API-001 §9, §9.1). Attacked through the real
// store commands: replay of the original result, a changed request, scope, rollback and refusal leaving the key
// unconsumed, concurrent first attempts, an uncommitted first attempt that must not poison the key, interaction with
// the expected-version check, the append-only table as the runtime role, and the migration.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func idemCtx(principal, route, key, hash string) context.Context {
	return domain.WithIdempotency(context.Background(), domain.IdempotencyClaim{PrincipalID: principal, RouteTemplate: route, Key: key, RequestHash: hash})
}

func h64(s string) string { return fmt.Sprintf("%064x", []byte(s)) }

func claimRows(t *testing.T, tenant string) int {
	t.Helper()
	var n int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM command_idempotency WHERE tenant_id = $1`, tenant).Scan(&n))
	return n
}

func certifiedOnce(t *testing.T) (*scenario, int64) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	return sc, runVersion(t, sc.tenantID, sc.run.RunID)
}

// ── replay ───────────────────────────────────────────────────────────────────

func TestIdempotentCommand_ReplaysTheOriginalResult(t *testing.T) {
	ctx := context.Background()
	sc, v := certifiedOnce(t)
	const route = "/v1/reconciliation-runs/{run_id}/certify"
	key := uuid.NewString()

	cert, created, err := testStore.CertifyRun(domain.WithExpectedVersion(idemCtx("certifier-1", route, key, h64("a")), v), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 1, claimRows(t, sc.tenantID))

	// Same key, same request, again: the original result, and no second certificate.
	_, _, err = testStore.CertifyRun(idemCtx("certifier-1", route, key, h64("a")), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	replay, ok := domain.AsReplay(err)
	require.True(t, ok, "got %v", err)
	require.Equal(t, 201, replay.Status, "the original status, not 200")
	want, _ := json.Marshal(cert)
	require.JSONEq(t, string(want), string(replay.Body), "the original body")
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates WHERE run_id = $1`, sc.run.RunID).Scan(&n))
	require.Equal(t, 1, n)

	// The HTTP layer's cheap pre-check sees the same record.
	rec, err := testStore.LookupCommand(ctx, sc.tenantID, domain.IdempotencyClaim{PrincipalID: "certifier-1", RouteTemplate: route, Key: key})
	require.NoError(t, err)
	require.NotNil(t, rec)
	require.Equal(t, h64("a"), rec.RequestHash)
	require.Equal(t, 201, rec.Status)

	t.Run("the same key with a different request is a conflict, not a replay", func(t *testing.T) {
		_, _, err := testStore.CertifyRun(idemCtx("certifier-1", route, key, h64("b")), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
		require.ErrorIs(t, err, domain.ErrIdempotencyKeyConflict)
	})
}

func TestIdempotentCommand_ScopeIsTenantPrincipalRouteAndKey(t *testing.T) {
	ctx := context.Background()
	tenant, entity := newTenant(), newLE()
	key := uuid.NewString()
	start := func(c context.Context, acct string) error {
		_, _, err := testStore.StartRun(c, tenant, startReq(tenant, entity, acct, "2026-11-30", newCorr()), "preparer-1")
		return err
	}
	// The same key under another principal, another route template and another tenant is another command.
	require.NoError(t, start(idemCtx("alice", "/v1/reconciliation-runs", key, h64("1")), newAcct()))
	require.NoError(t, start(idemCtx("bob", "/v1/reconciliation-runs", key, h64("1")), newAcct()))
	require.NoError(t, start(idemCtx("alice", "/v1/reconciliation-runs/other", key, h64("1")), newAcct()))
	require.Equal(t, 3, claimRows(t, tenant))

	other := newTenant()
	_, _, err := testStore.StartRun(idemCtx("alice", "/v1/reconciliation-runs", key, h64("1")), other, startReq(other, newLE(), newAcct(), "2026-11-30", newCorr()), "preparer-1")
	require.NoError(t, err)
	require.Equal(t, 1, claimRows(t, other))

	rec, err := testStore.LookupCommand(ctx, other, domain.IdempotencyClaim{PrincipalID: "bob", RouteTemplate: "/v1/reconciliation-runs", Key: key})
	require.NoError(t, err)
	require.Nil(t, rec, "another tenant's (or principal's) record is invisible")
}

// ── rollback and refusal leave the key unconsumed ───────────────────────────

func TestIdempotentCommand_FailureLeavesTheKeyUnconsumed(t *testing.T) {
	sc, v := certifiedOnce(t)
	const route = "/v1/reconciliation-runs/{run_id}/certify"
	key := uuid.NewString()
	claim := func() context.Context { return idemCtx("certifier-1", route, key, h64("a")) }

	// A stale version (412), a refused certification and a busy account all roll back with the claim.
	_, _, err := testStore.CertifyRun(domain.WithExpectedVersion(claim(), v-1), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrStaleVersion)
	require.Zero(t, claimRows(t, sc.tenantID), "a stale-version refusal consumes nothing")

	_, _, err = testStore.CertifyRun(claim(), sc.tenantID, sc.run.RunID, "creator-1", newCorr()) // the run's creator may not certify it
	require.Error(t, err)
	require.Zero(t, claimRows(t, sc.tenantID), "any refusal consumes nothing")

	h := holdExclusive(t, sc.tenantID, sc.acctID, sc.date)
	_, _, err = busyStore(200*time.Millisecond).CertifyRun(claim(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrReconciliationBusy)
	h.release(t)
	require.Zero(t, claimRows(t, sc.tenantID), "a busy refusal consumes nothing")

	// The same key, now with the right version, runs once.
	_, created, err := testStore.CertifyRun(domain.WithExpectedVersion(claim(), v), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 1, claimRows(t, sc.tenantID))
}

// Idempotency is evaluated before the version check (ZS-API-001 §5): a retry whose ETag has since moved still gets
// the original result.
func TestIdempotentCommand_ReplayComesBeforeTheVersionCheck(t *testing.T) {
	sc, v := certifiedOnce(t)
	const route = "/v1/reconciliation-runs/{run_id}/certify"
	key := uuid.NewString()
	_, _, err := testStore.CertifyRun(domain.WithExpectedVersion(idemCtx("c1", route, key, h64("a")), v), sc.tenantID, sc.run.RunID, "c1", newCorr())
	require.NoError(t, err)
	require.Greater(t, runVersion(t, sc.tenantID, sc.run.RunID), v)

	_, _, err = testStore.CertifyRun(domain.WithExpectedVersion(idemCtx("c1", route, key, h64("a")), v), sc.tenantID, sc.run.RunID, "c1", newCorr())
	_, ok := domain.AsReplay(err)
	require.True(t, ok, "a stale If-Match on a completed key replays, it does not answer 412: %v", err)
}

// ── concurrency, and the crash that never committed ──────────────────────────

func TestIdempotentCommand_ConcurrentFirstAttemptsRunOnce(t *testing.T) {
	ctx := context.Background()
	sc, v := certifiedOnce(t)
	const route = "/v1/reconciliation-runs/{run_id}/certify"
	key := uuid.NewString()

	var wg sync.WaitGroup
	type outcome struct {
		created bool
		replay  *domain.IdempotentReplay
		err     error
	}
	out := make(chan outcome, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, created, err := testStore.CertifyRun(domain.WithExpectedVersion(idemCtx("c1", route, key, h64("a")), v), sc.tenantID, sc.run.RunID, "c1", newCorr())
			r, _ := domain.AsReplay(err)
			out <- outcome{created, r, err}
		}()
	}
	wg.Wait()
	close(out)
	created, replays := 0, 0
	for o := range out {
		switch {
		case o.err == nil && o.created:
			created++
		case o.replay != nil:
			replays++
		default:
			t.Fatalf("unexpected outcome: %+v", o)
		}
	}
	require.Equal(t, 1, created, "exactly one attempt ran the command")
	require.Equal(t, 9, replays, "the rest replayed its result")
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates WHERE run_id = $1`, sc.run.RunID).Scan(&n))
	require.Equal(t, 1, n)
	require.Equal(t, 1, claimRows(t, sc.tenantID))
}

func TestIdempotentCommand_ConcurrentDifferentRequestsUnderOneKeyConflict(t *testing.T) {
	tenant, entity := newTenant(), newLE()
	key := uuid.NewString()
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := testStore.StartRun(idemCtx("p", "/v1/reconciliation-runs", key, h64(fmt.Sprint(i%2))), tenant,
				startReq(tenant, entity, newAcct(), "2026-11-30", newCorr()), "preparer-1")
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	ok, conflict, replay := 0, 0, 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case func() bool { _, r := domain.AsReplay(err); return r }():
			replay++
		default:
			require.ErrorIs(t, err, domain.ErrIdempotencyKeyConflict)
			conflict++
		}
	}
	require.Equal(t, 1, ok, "one request won the key")
	require.Equal(t, 5, replay+conflict)
	require.Equal(t, 1, claimRows(t, tenant))
}

// A first attempt that never commits (a crash, a lost connection) must not poison the key: the retry waits for that
// transaction to end, then runs. And if the first attempt did commit, the retry replays it.
func TestIdempotentCommand_AnUncommittedFirstAttemptNeverPoisonsTheKey(t *testing.T) {
	ctx := context.Background()
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprintf("first attempt commits=%v", commit), func(t *testing.T) {
			tenant, entity, acct := newTenant(), newLE(), newAcct()
			key := uuid.NewString()
			const route = "/v1/reconciliation-runs"
			claim := idemCtx("p", route, key, h64("a"))

			// The "first attempt": claims the key in an open transaction, like a command mid-flight.
			tx, err := testPool.Begin(ctx)
			require.NoError(t, err)
			defer tx.Rollback(ctx)
			_, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, principal_id, route_template, idempotency_key, request_hash)
				VALUES ($1, 'p', $2, $3, $4)`, tenant, route, key, h64("a"))
			require.NoError(t, err)

			type res struct {
				created bool
				err     error
			}
			done := make(chan res, 1)
			go func() {
				_, created, err := testStore.StartRun(claim, tenant, startReq(tenant, entity, acct, "2026-11-30", newCorr()), "preparer-1")
				done <- res{created, err}
			}()
			require.Eventually(t, func() bool {
				var n int
				_ = testPool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND wait_event = 'transactionid'`).Scan(&n)
				return n >= 1
			}, 10*time.Second, 20*time.Millisecond, "the retry must wait for the open transaction, not run beside it")
			select {
			case r := <-done:
				t.Fatalf("the retry finished while the first attempt was open: %+v", r)
			default:
			}

			if commit {
				_, err = tx.Exec(ctx, `UPDATE command_idempotency SET result_status = 201, result_body = '{"first":true}'
					WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
				require.NoError(t, err)
				require.NoError(t, tx.Commit(ctx))
				r := <-done
				replay, ok := domain.AsReplay(r.err)
				require.True(t, ok, "got %v", r.err)
				require.JSONEq(t, `{"first":true}`, string(replay.Body))
				var runs int
				require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_runs WHERE tenant_id = $1`, tenant).Scan(&runs))
				require.Zero(t, runs, "the retry did not run the command a second time")
			} else {
				require.NoError(t, tx.Rollback(ctx))
				r := <-done
				require.NoError(t, r.err)
				require.True(t, r.created, "the first attempt vanished, so the retry ran the command")
				require.Equal(t, 1, claimRows(t, tenant))
			}
		})
	}
}

// ── the reproduced defects, fixed by a key ───────────────────────────────────

func TestIdempotentCommand_GroupConfirmRetryReplaysInsteadOfFailing(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g := e.proposed(t, e.receipt, e.j1, "5000")
	cur, err := e.st.GetMatchGroup(e.ctx, e.tenant, g.MatchGroupID)
	require.NoError(t, err)
	const route = "/v1/match-groups/{match_group_id}/confirm"
	key := uuid.NewString()
	ctxk := func() context.Context {
		return domain.WithExpectedVersion(idemCtx("checker-1", route, key, h64("c")), cur.Version)
	}

	first, err := e.st.ConfirmMatchGroup(ctxk(), e.tenant, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	// The lost-response retry: before BR-13 this answered "invalid transition" (reproduced); now the original result.
	_, err = e.st.ConfirmMatchGroup(ctxk(), e.tenant, g.MatchGroupID, "checker-1")
	replay, ok := domain.AsReplay(err)
	require.True(t, ok, "got %v", err)
	want, _ := json.Marshal(first)
	require.JSONEq(t, string(want), string(replay.Body))
}

func TestIdempotentCommand_DeclareItemSameKeyDifferentBodyIsAConflict(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	const route = "/v1/reconciliation-runs/{run_id}/reconciling-items"
	key := uuid.NewString()
	req := func(cat, reason string) domain.DeclareReconcilingItemRequest {
		return domain.DeclareReconcilingItemRequest{BookRecordID: cheque.RecordID, Category: cat, ExpectedClearingDate: "2026-12-03",
			Reason: reason, EvidenceRefs: []string{"doc:1"}, CorrelationID: "corr-fixed"}
	}
	_, created, err := testStore.DeclareReconcilingItem(idemCtx("preparer-1", route, key, h64("body-1")), sc.tenantID, sc.run.RunID, "preparer-1",
		req(domain.ReconcilingCategoryOutstandingPayment, "cheque 4471 not presented"))
	require.NoError(t, err)
	require.True(t, created)
	// Before BR-13 this silently returned the first item as a success (reproduced). Now: a client error.
	_, _, err = testStore.DeclareReconcilingItem(idemCtx("preparer-1", route, key, h64("body-2")), sc.tenantID, sc.run.RunID, "preparer-1",
		req(domain.ReconcilingCategoryDepositInTransit, "a completely different reason"))
	require.ErrorIs(t, err, domain.ErrIdempotencyKeyConflict)
	// The same request again is a replay.
	_, _, err = testStore.DeclareReconcilingItem(idemCtx("preparer-1", route, key, h64("body-1")), sc.tenantID, sc.run.RunID, "preparer-1",
		req(domain.ReconcilingCategoryOutstandingPayment, "cheque 4471 not presented"))
	_, ok := domain.AsReplay(err)
	require.True(t, ok, "got %v", err)
}

func TestIdempotentCommand_EveryWrappedCommandClaimsOnce(t *testing.T) {
	ctx := context.Background()
	t.Run("supersede", func(t *testing.T) {
		tenant, entity, acct := newTenant(), newLE(), newAcct()
		first, _, err := testStore.StartRun(ctx, tenant, startReq(tenant, entity, acct, "2026-11-30", "c1"), "p")
		require.NoError(t, err)
		k := idemCtx("p", "/v1/reconciliation-runs/{run_id}/reperform", uuid.NewString(), h64("s"))
		next, err := testStore.SupersedeRun(k, tenant, first.RunID, "p", newCorr())
		require.NoError(t, err)
		_, err = testStore.SupersedeRun(k, tenant, first.RunID, "p", newCorr())
		r, ok := domain.AsReplay(err)
		require.True(t, ok)
		require.Equal(t, 201, r.Status)
		require.Contains(t, string(r.Body), next.RunID)
	})
	t.Run("bind policy", func(t *testing.T) {
		sc := newScenario(t, 0, "0", "0")
		other := mustPolicy(t, sc.tenantID, sc.leID, 0, exact.Must("0"), exact.Must("0"), "EUR")
		k := idemCtx("p", "/v1/reconciliation-runs/{run_id}/bind-policy", uuid.NewString(), h64("b"))
		_, err := testStore.BindPolicy(k, sc.tenantID, sc.run.RunID, other.PolicyID)
		require.NoError(t, err)
		_, err = testStore.BindPolicy(k, sc.tenantID, sc.run.RunID, other.PolicyID)
		_, ok := domain.AsReplay(err)
		require.True(t, ok)
	})
	t.Run("item decision", func(t *testing.T) {
		sc := newScenario(t, 0, "0", "0")
		cheque := sc.withCheque(t)
		item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
		require.NoError(t, err)
		k := idemCtx("controller-1", "/v1/reconciling-items/{id}/approve", uuid.NewString(), h64("i"))
		_, err = testStore.DecideReconcilingItem(k, sc.tenantID, item.ReconcilingItemID, "controller-1", true, "")
		require.NoError(t, err)
		_, err = testStore.DecideReconcilingItem(k, sc.tenantID, item.ReconcilingItemID, "controller-1", true, "")
		_, ok := domain.AsReplay(err)
		require.True(t, ok)
	})
	t.Run("freeze", func(t *testing.T) {
		sc := newScenario(t, 0, "0", "0")
		b := book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"))
		b = withGL(b, sc.date, "EUR", glOf("10000", b))
		bank := bnk03Bank("EUR", "10000", lineIn("EUR", "5000"), lineIn("EUR", "-1200"))
		k := idemCtx("p", "/v1/reconciliation-runs/{run_id}/freeze", uuid.NewString(), h64("f"))
		_, created, err := testStore.FreezePopulation(k, sc.tenantID, sc.run.RunID, "p", newCorr(), b, bank)
		require.NoError(t, err)
		require.True(t, created)
		_, _, err = testStore.FreezePopulation(k, sc.tenantID, sc.run.RunID, "p", newCorr(), b, bank)
		r, ok := domain.AsReplay(err)
		require.True(t, ok)
		require.Equal(t, 201, r.Status)
	})
	t.Run("propose group", func(t *testing.T) {
		e := newEFX(t, confirmAndProposeRules)
		k := idemCtx("maker-1", "/v1/match-groups", uuid.NewString(), h64("g"))
		refs := []domain.MatchGroupRef{jref(e.j1, "5000"), jref(e.j2, "-1200")}
		lines := []string{e.receipt.LineID, e.payment.LineID}
		_, err := e.st.ProposeMatchGroup(k, e.tenant, lines, refs, "maker-1")
		require.NoError(t, err)
		_, err = e.st.ProposeMatchGroup(k, e.tenant, lines, refs, "maker-1")
		_, ok := domain.AsReplay(err)
		require.True(t, ok)
	})
}

// ── the table, as the runtime role ───────────────────────────────────────────

func TestCommandIdempotencyTable_AppendOnlyAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	tenant := uuid.NewString()
	key := uuid.NewString()
	insert := func(tx pgx.Tx, k string, withResult bool) error {
		if _, err := tx.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, principal_id, route_template, idempotency_key, request_hash)
			VALUES ($1, 'p', '/r', $2, $3)`, tenant, k, h64("x")); err != nil {
			return err
		}
		if withResult {
			_, err := tx.Exec(ctx, `UPDATE command_idempotency SET result_status = 200, result_body = '{}' WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, k)
			return err
		}
		return nil
	}
	commit := func(fn func(tx pgx.Tx) error) error {
		tx, err := appRole(t).Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant)
		require.NoError(t, err)
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	require.NoError(t, commit(func(tx pgx.Tx) error { return insert(tx, key, true) }), "claim + result in one transaction commits")

	t.Run("a claim without its result cannot be committed", func(t *testing.T) {
		err := commit(func(tx pgx.Tx) error { return insert(tx, uuid.NewString(), false) })
		var pe *pgconn.PgError
		require.True(t, errors.As(err, &pe), "got %v", err)
		require.Equal(t, "23514", pe.Code)
		require.Equal(t, "command_idempotency_completed", pe.ConstraintName)
	})
	t.Run("a recorded claim can never change or be deleted", func(t *testing.T) {
		err := commit(func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE command_idempotency SET result_body = '{"forged":true}' WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
			return err
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "append-only")
		err = commit(func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM command_idempotency WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
			return err
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "append-only")
	})
	t.Run("only a success result and a well-formed key are storable", func(t *testing.T) {
		require.Error(t, commit(func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, principal_id, route_template, idempotency_key, request_hash, result_status, result_body, completed_at)
				VALUES ($1, 'p', '/r', $2, $3, 500, '{}', now())`, tenant, uuid.NewString(), h64("x")); err != nil {
				return err
			}
			return nil
		}), "a 5xx is never a stored result")
		require.Error(t, commit(func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, principal_id, route_template, idempotency_key, request_hash)
				VALUES ($1, 'p', '/r', 'has space', $2)`, tenant, h64("x"))
			return err
		}), "a key with whitespace")
	})
	t.Run("tenant isolation: another tenant sees nothing", func(t *testing.T) {
		tx, err := appRole(t).Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, uuid.NewString())
		require.NoError(t, err)
		var n int
		require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM command_idempotency`).Scan(&n))
		require.Zero(t, n)
	})
}

// ── the migration ────────────────────────────────────────────────────────────

func TestCommandIdempotencyMigration_RollbackKeepsRecordsAndReapplyRestoresThem(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000033_command_idempotency.up.sql"), readMigrationFile(t, "000033_command_idempotency.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })
	exists := func(name string) (b bool) {
		require.NoError(t, testPool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&b))
		return
	}
	tenant, entity := newTenant(), newLE()
	key := uuid.NewString()
	_, _, err := testStore.StartRun(idemCtx("p", "/v1/reconciliation-runs", key, h64("a")), tenant, startReq(tenant, entity, newAcct(), "2026-11-30", newCorr()), "p")
	require.NoError(t, err)

	_, err = testPool.Exec(ctx, down)
	require.NoError(t, err, "the down migration runs cleanly")
	require.False(t, exists("command_idempotency"))
	require.True(t, exists("command_idempotency_retained"), "the records are kept")
	_, err = testPool.Exec(ctx, `DELETE FROM command_idempotency_retained`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "append-only", "and stay immutable while retained")
	_, err = testPool.Exec(ctx, down)
	require.NoError(t, err, "a second down is harmless")

	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "the up migration applies again")
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "and is re-runnable")
	require.True(t, exists("command_idempotency"))
	require.False(t, exists("command_idempotency_retained"), "restored, not duplicated")
	require.Equal(t, 1, claimRows(t, tenant), "the claim recorded before the rollback is back")
	_, _, err = testStore.StartRun(idemCtx("p", "/v1/reconciliation-runs", key, h64("a")), tenant, startReq(tenant, entity, newAcct(), "2026-11-30", newCorr()), "p")
	_, ok := domain.AsReplay(err)
	require.True(t, ok, "and it still replays")
}
