//go:build integration

package store_test

// BR-17g (migration 000028): a stale automatic proposal cannot be confirmed, a run's policy is frozen once it
// leaves DRAFT, and certification's preparer set follows an automatic match to every run whose population holds
// its line. The rules are attacked three ways: the real store paths (confirm group, confirm line, certify), raw
// SQL as the runtime role (any writer), and the migration itself (mutation check, rollback, re-apply).

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

// proposed records a PROPOSE-pass automatic group for the line against the journal (a human checker decides it).
func (e *efx) proposed(t *testing.T, line domain.BankLine, journal, amount string) *domain.MatchGroup {
	t.Helper()
	g, _, err := e.record(e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{line.LineID}, jref(journal, amount)))
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupProposed, g.Status)
	return g
}

func (e *efx) setRun(t *testing.T, set string, args ...any) {
	t.Helper()
	_, err := testPool.Exec(context.Background(), `UPDATE reconciliation_runs SET `+set+` WHERE run_id = $1`, append([]any{e.sc.run.RunID}, args...)...)
	require.NoError(t, err)
}

func groupStatus(t *testing.T, id string) string {
	t.Helper()
	var s string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT status FROM bank_match_groups WHERE match_group_id = $1`, id).Scan(&s))
	return s
}

func requireDBMarker(t *testing.T, err error, constraint, msg string) {
	t.Helper()
	var pe *pgconn.PgError
	require.True(t, errors.As(err, &pe), "%s: expected a database error, got %v", msg, err)
	require.Equal(t, "23514", pe.Code, msg)
	require.Equal(t, constraint, pe.ConstraintName, msg)
}

// ── 1. stale proposals, through the service ──────────────────────────────────

func TestStaleProposal_ConfirmAfterSupersedeIsRefusedAndRejectStaysAllowed(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	multi := e.proposed(t, e.receipt, e.j1, "5000")
	single := e.proposed(t, e.payment, e.j2, "-1200")

	// Both are confirmable while the run can still change.
	_, err := e.st.SupersedeRun(e.ctx, e.tenant, e.sc.run.RunID, "reperformer-1", newCorr())
	require.NoError(t, err)

	t.Run("the group endpoint", func(t *testing.T) {
		_, err := e.st.ConfirmMatchGroup(e.ctx, e.tenant, multi.MatchGroupID, "checker-1")
		require.ErrorIs(t, err, domain.ErrStaleProposal)
		require.Equal(t, "PROPOSED", groupStatus(t, multi.MatchGroupID))
		require.Equal(t, "PENDING_CONFIRMATION", e.lineStatus(e.receipt.LineID), "nothing was half-applied")
		require.Equal(t, 0, e.events(e.receipt.LineID, "matched"))
	})
	t.Run("the single-line endpoint reaches the same guard", func(t *testing.T) {
		_, err := e.st.ConfirmMatch(e.ctx, e.tenant, e.payment.LineID, "checker-1")
		require.ErrorIs(t, err, domain.ErrStaleProposal)
		require.Equal(t, "PENDING_CONFIRMATION", e.lineStatus(e.payment.LineID), "the line's MATCHED update rolled back with it")
		require.Equal(t, "PROPOSED", groupStatus(t, single.MatchGroupID))
		require.Equal(t, 0, e.events(e.payment.LineID, "matched"))
	})
	t.Run("rejecting a stale proposal stays allowed", func(t *testing.T) {
		g, err := e.st.RejectMatchGroup(e.ctx, e.tenant, multi.MatchGroupID, "checker-1", "run superseded")
		require.NoError(t, err)
		require.Equal(t, domain.MatchGroupRejected, g.Status)
		require.Equal(t, "EXCEPTION", e.lineStatus(e.receipt.LineID))
	})
}

func TestStaleProposal_OnlyARunThatCanStillChangeConfirms(t *testing.T) {
	for _, tc := range []struct {
		status string
		set    string
		stale  bool
	}{
		{"EXCEPTIONS_OPEN", `status = 'EXCEPTIONS_OPEN'`, false},
		{"READY_FOR_CERTIFICATION", `status = 'READY_FOR_CERTIFICATION'`, false},
		{"FAILED", `status = 'FAILED'`, true},
		{"CERTIFIED", `status = 'CERTIFIED', certified_by_principal_id = 'certifier-1', certified_at = now()`, true},
	} {
		t.Run(tc.status, func(t *testing.T) {
			e := newEFX(t, confirmAndProposeRules)
			g := e.proposed(t, e.receipt, e.j1, "5000")
			e.setRun(t, tc.set)
			_, err := e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "checker-1")
			if tc.stale {
				require.ErrorIs(t, err, domain.ErrStaleProposal)
				require.Equal(t, "PROPOSED", groupStatus(t, g.MatchGroupID))
			} else {
				require.NoError(t, err)
				require.Equal(t, "CONFIRMED", groupStatus(t, g.MatchGroupID))
			}
		})
	}
}

// A manual group has no run and is never judged by the rule.
func TestStaleProposal_ManualGroupsAreUnaffected(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	e.setRun(t, `status = 'FAILED'`)
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.receipt.LineID, e.j1, "matcher-1"), "a direct manual match needs no live run here")
}

// ── 2. the race: a supersede in flight ───────────────────────────────────────

// A supersede that has retired the run but not yet committed holds the run row. The confirm must wait for it and
// then find the run retired, not read "live" and commit a confirm onto a retired run.
func TestStaleProposal_ConfirmWaitsForASupersedeInFlight(t *testing.T) {
	ctx := context.Background()
	e := newEFX(t, confirmAndProposeRules)
	g := e.proposed(t, e.receipt, e.j1, "5000")

	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `UPDATE reconciliation_runs SET status = 'SUPERSEDED' WHERE run_id = $1`, e.sc.run.RunID)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "checker-1")
		done <- err
	}()

	require.Eventually(t, func() bool {
		var n int
		_ = testPool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query ILIKE '%reconciliation_runs%FOR SHARE%'`).Scan(&n)
		return n == 1
	}, 10*time.Second, 25*time.Millisecond, "the confirm must be waiting on the run row, not deciding on a stale read")
	select {
	case err := <-done:
		t.Fatalf("the confirm finished while the supersede was uncommitted: %v", err)
	default:
	}

	require.NoError(t, tx.Commit(ctx))
	select {
	case err := <-done:
		require.ErrorIs(t, err, domain.ErrStaleProposal)
	case <-time.After(10 * time.Second):
		t.Fatal("the confirm never finished after the supersede committed")
	}
	require.Equal(t, "PROPOSED", groupStatus(t, g.MatchGroupID))
}

// Confirms share the lock: one confirm in flight never delays another.
func TestStaleProposal_ConfirmsDoNotBlockEachOther(t *testing.T) {
	ctx := context.Background()
	e := newEFX(t, confirmAndProposeRules)
	g := e.proposed(t, e.receipt, e.j1, "5000")

	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `SELECT 1 FROM reconciliation_runs WHERE run_id = $1 FOR SHARE`, e.sc.run.RunID)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "checker-1")
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a confirm waited behind another confirm's shared lock")
	}
}

// ── 3. the database backstop, as the runtime role ────────────────────────────

func TestStaleProposal_RawSQLAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	e := newEFX(t, confirmAndProposeRules)
	live := e.proposed(t, e.receipt, e.j1, "5000")
	stale := e.proposed(t, e.payment, e.j2, "-1200")
	confirm := func(id string) func(tx pgx.Tx) error {
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'CONFIRMED', decided_by_principal_id = 'checker-1', decided_at = now()
				WHERE match_group_id = $1`, id)
			return err
		}
	}
	reject := func(id string) func(tx pgx.Tx) error {
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'REJECTED', decided_by_principal_id = 'checker-1', decided_at = now(),
				decision_reason = 'stale' WHERE match_group_id = $1`, id)
			return err
		}
	}
	require.NoError(t, asApp(t, e.tenant, confirm(live.MatchGroupID)), "a run that can still change confirms")

	e.setRun(t, `status = 'SUPERSEDED'`)
	requireDBMarker(t, asApp(t, e.tenant, confirm(stale.MatchGroupID)), "stale_automatic_proposal", "a retired run's proposal")
	require.NoError(t, asApp(t, e.tenant, reject(stale.MatchGroupID)), "rejecting stays allowed")

	t.Run("mutation check: without the trigger the same write succeeds", func(t *testing.T) {
		again := e.proposedOnRetired(t)
		tx, err := testPool.Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, `DROP TRIGGER trg_guard_stale_automatic_confirm ON bank_match_groups`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'CONFIRMED', decided_by_principal_id = 'checker-1', decided_at = now()
			WHERE match_group_id = $1`, again)
		require.NoError(t, err, "that trigger is what refuses it")
	})
}

// proposedOnRetired inserts a PROPOSED automatic group directly on the (already retired) run, which the insert
// guard would refuse through the service: it stands for a proposal made before the run was retired.
func (e *efx) proposedOnRetired(t *testing.T) string {
	t.Helper()
	// A proposal made while the run could change: build it on a fresh efx, then retire that run.
	f := newEFX(t, confirmAndProposeRules)
	g := f.proposed(t, f.spare, f.j3, "5000")
	f.setRun(t, `status = 'SUPERSEDED'`)
	return g.MatchGroupID
}

// ── 4. the policy freeze ─────────────────────────────────────────────────────

func TestRunPolicyFrozen_RawSQLAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	change := map[string]string{
		"policy_id":             `policy_id = gen_random_uuid()`,
		"policy_version":        `policy_version = 9`,
		"max_unmatched_count":   `max_unmatched_count = 5`,
		"max_unmatched_pct":     `max_unmatched_pct = 0.5`,
		"max_unresolved_amount": `max_unresolved_amount = 100`,
		"policy_currency":       `policy_currency = 'USD'`,
	}
	exec := func(tenant, run, set string) error {
		return asApp(t, tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET `+set+` WHERE run_id = $1`, run)
			return err
		})
	}

	for _, status := range []string{"RUNNING", "EXCEPTIONS_OPEN", "READY_FOR_CERTIFICATION", "FAILED"} {
		t.Run("refused on a "+status+" run", func(t *testing.T) {
			tenant := uuid.NewString()
			run := seedRun(t, tenant, uuid.NewString(), uuid.NewString(), "2026-11-30", status, nil, nil)
			for col, set := range change {
				requireDBMarker(t, exec(tenant, run, set), "run_policy_frozen", col)
			}
			require.NoError(t, exec(tenant, run, `policy_version = policy_version, updated_at = now()`),
				"writing the same value, or another column, is not a change")
		})
	}
	t.Run("a DRAFT run can still be bound", func(t *testing.T) {
		tenant := uuid.NewString()
		run := seedRun(t, tenant, uuid.NewString(), uuid.NewString(), "2026-11-30", "DRAFT", nil, nil)
		for col, set := range change {
			require.NoError(t, exec(tenant, run, set), col)
		}
		// One transaction (asApp rolls back): binding while starting is still a DRAFT write; the next statement is not.
		err := asApp(t, tenant, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET status = 'RUNNING', policy_version = 11 WHERE run_id = $1`, run); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET policy_version = 12 WHERE run_id = $1`, run)
			return err
		})
		requireDBMarker(t, err, "run_policy_frozen", "binding and starting in one statement is a DRAFT write, and then it is frozen")
	})
	t.Run("through the service", func(t *testing.T) {
		sc := newScenario(t, 0, "0", "0")
		sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
		other := mustPolicy(t, sc.tenantID, sc.leID, 0, exact.Must("0"), exact.Must("0"), "EUR") // not wider: the policy service refuses to widen while a run is active
		_, err := testStore.BindPolicy(ctx, sc.tenantID, sc.run.RunID, other.PolicyID)
		require.ErrorIs(t, err, domain.ErrRunInvalidTransition, "the service refuses first")
		var count int
		require.NoError(t, testPool.QueryRow(ctx, `SELECT max_unmatched_count FROM reconciliation_runs WHERE run_id = $1`, sc.run.RunID).Scan(&count))
		require.Zero(t, count, "and the run keeps the policy it started with")
	})
	t.Run("mutation check: without the trigger a started run's policy is rewritten", func(t *testing.T) {
		tenant := uuid.NewString()
		run := seedRun(t, tenant, uuid.NewString(), uuid.NewString(), "2026-11-30", "RUNNING", nil, nil)
		tx, err := testPool.Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, `DROP TRIGGER trg_guard_run_policy_frozen ON reconciliation_runs`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `UPDATE reconciliation_runs SET max_unmatched_count = 5 WHERE run_id = $1`, run)
		require.NoError(t, err, "that trigger is what refuses it")
	})
}

// ── 5. certification's preparer set ──────────────────────────────────────────

// The candidate defect, reproduced: the preparer set keyed automatic groups by run_id, so when a run was
// superseded, the people and the engine identity behind its automatic matches (here a rejected proposal and the
// engine that executed it) were outside the successor's set although the successor's population holds the very
// lines they worked on.
func TestCertify_AutomaticMatchesOfASupersededRunStayInThePreparerSet(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g, _, err := e.st.RecordEngineMatch(e.ctx, e.tenant, e.sc.run.RunID, "preparer-2", newCorr(),
		e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID}, jref(e.j1, "5000")))
	require.NoError(t, err)
	_, err = e.st.RejectMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "rejector-1", "wrong customer")
	require.NoError(t, err)

	next, err := e.st.SupersedeRun(e.ctx, e.tenant, e.sc.run.RunID, "reperformer-1", newCorr())
	require.NoError(t, err)
	b := book(bookItem(e.j1, "5000"), bookItem(e.j2, "-1200"), bookItem(e.j3, "5000"))
	_, _, err = e.st.FreezePopulation(context.Background(), e.tenant, next.RunID, "freezer-2", newCorr(),
		withGL(b, e.sc.date, "EUR", glOf("10000", b)), e.sc.bank)
	require.NoError(t, err)
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.receipt.LineID, e.j1, "matcher-1"))
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.payment.LineID, e.j2, "matcher-1"))
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.spare.LineID, e.j3, "matcher-1"))

	// The engine's identity was rotated, so only the group's own record names it.
	rotated := store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithEngineIdentity("engine-v2"))
	certify := func(who string) error {
		_, _, err := rotated.CertifyRun(context.Background(), e.tenant, next.RunID, who, newCorr())
		return err
	}
	require.ErrorIs(t, certify("preparer-2"), domain.ErrRunSelfCertificationForbidden, "the preparer of the superseded run's proposal")
	require.ErrorIs(t, certify("rejector-1"), domain.ErrRunSelfCertificationForbidden, "its checker")
	require.ErrorIs(t, certify(engineID), domain.ErrRunSelfCertificationForbidden, "the engine that executed it")
	require.NoError(t, certify("certifier-1"), "an independent certifier still can")
}

// An automatic group that touches none of the run's population stays out of its set.
func TestCertify_UnrelatedAutomaticGroupsDoNotWidenThePreparerSet(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	other := newEFX(t, confirmAndProposeRules)
	_, _, err := other.st.RecordEngineMatch(other.ctx, other.tenant, other.sc.run.RunID, "stranger-1", newCorr(),
		other.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{other.receipt.LineID}, jref(other.j1, "5000")))
	require.NoError(t, err)
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.receipt.LineID, e.j1, "matcher-1"))
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.payment.LineID, e.j2, "matcher-1"))
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.spare.LineID, e.j3, "matcher-1"))
	_, _, err = e.st.CertifyRun(context.Background(), e.tenant, e.sc.run.RunID, "stranger-1", newCorr())
	require.NoError(t, err, "another tenant's preparer is not this run's preparer")
}

// ── 6. the migration ─────────────────────────────────────────────────────────

func TestStaleProposalMigration_RollbackAndReapply(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000028_stale_proposals_and_policy_freeze.up.sql"), readMigrationFile(t, "000028_stale_proposals_and_policy_freeze.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })
	count := func() int {
		var n int
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('trg_guard_stale_automatic_confirm', 'trg_guard_run_policy_frozen')`).Scan(&n))
		return n
	}
	require.Equal(t, 2, count())

	_, err := testPool.Exec(ctx, down)
	require.NoError(t, err, "the down migration runs cleanly")
	require.Zero(t, count(), "and leaves no trigger behind")
	var fn int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('guard_stale_automatic_confirm', 'guard_run_policy_frozen')`).Scan(&fn))
	require.Zero(t, fn, "or function")

	tenant := uuid.NewString()
	run := seedRun(t, tenant, uuid.NewString(), uuid.NewString(), "2026-11-30", "RUNNING", nil, nil)
	require.NoError(t, asApp(t, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET max_unmatched_count = 5 WHERE run_id = $1`, run)
		return err
	}), "rolled back: the old behaviour, data untouched")

	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "the up migration applies again")
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "and is re-runnable")
	require.Equal(t, 2, count())
	err = asApp(t, tenant, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE reconciliation_runs SET max_unmatched_count = 6 WHERE run_id = $1`, run)
		return err
	})
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "run_policy_frozen"), "enforced again: %v", err)
}
