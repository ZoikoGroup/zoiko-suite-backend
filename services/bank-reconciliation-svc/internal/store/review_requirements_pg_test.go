//go:build integration

package store_test

// BR-17h, CTO directive D3.4: executing a governed supersession marks the later runs that relied on the superseded
// run's items for review, period-status reports the blocker, and resolution is independent.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

func TestSupersession_MarksDownstreamRunsForReview(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	item, cheque := sc.outstanding(t)
	require.NoError(t, sc.certify())

	// Day 2 clears the cheque and certifies: it relied on day 1's item.
	next := sc.nextDay(t, "2026-12-02")
	presented := lineIn("EUR", "-300")
	next.freezeWith(t, "13500", "13800", presented)
	require.NoError(t, testStore.MatchStatementLine(next.ctx, next.tenantID, presented.LineID, cheque.JournalID, "matcher-1"))
	require.NoError(t, next.certify())
	require.Equal(t, "CLEARED", itemStatus(t, sc.tenantID, item.ReconcilingItemID))

	// An unrelated later run (DRAFT) is not marked.
	idle := sc.nextDay(t, "2026-12-05")

	gs := governedStore()
	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	_, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-1", true, "ok", newCorr())
	require.NoError(t, err)
	_, err = gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-1", newCorr())
	require.NoError(t, err)

	marked, err := gs.ListReviewRequirements(ctx, sc.tenantID, next.run.RunID)
	require.NoError(t, err)
	require.Len(t, marked, 1)
	require.Equal(t, "OPEN", marked[0].Status)
	require.Equal(t, sc.run.RunID, marked[0].CausedByRunID)
	require.Equal(t, q.RequestID, marked[0].CausedByRequestID)
	none, err := gs.ListReviewRequirements(ctx, sc.tenantID, idle.run.RunID)
	require.NoError(t, err)
	require.Empty(t, none, "a run that relied on nothing is not marked")

	// The close-facing status reports the in-progress amendment and the run needing review.
	status, err := gs.PeriodReconciliationStatus(ctx, sc.tenantID, sc.leID, "2026-11-01", "2026-12-31")
	require.NoError(t, err)
	var acct *domain.AccountReconciliationStatus
	for i := range status {
		if status[i].BankAccountID == sc.acctID {
			acct = &status[i]
		}
	}
	require.NotNil(t, acct)
	require.True(t, acct.AmendmentPending, "successor is not certified yet")
	require.Equal(t, []string{next.run.RunID}, acct.ReviewRequiredRunIDs)

	// Resolution: a note is required; the requester and the executor cannot resolve; an independent principal can, once.
	_, err = gs.ResolveReviewRequirement(ctx, sc.tenantID, next.run.RunID, marked[0].RequirementID, "reviewer-1", "  ")
	require.ErrorIs(t, err, domain.ErrReviewNoteRequired)
	for _, p := range []string{"requester-1", "executor-1"} {
		_, err = gs.ResolveReviewRequirement(ctx, sc.tenantID, next.run.RunID, marked[0].RequirementID, p, "reviewed")
		require.ErrorIs(t, err, domain.ErrReviewResolverNotIndependent, p)
	}
	_, err = gs.ResolveReviewRequirement(ctx, sc.tenantID, idle.run.RunID, marked[0].RequirementID, "reviewer-1", "reviewed")
	require.ErrorIs(t, err, domain.ErrReviewRequirementNotFound, "wrong run")
	done, err := gs.ResolveReviewRequirement(ctx, sc.tenantID, next.run.RunID, marked[0].RequirementID, "reviewer-1", "re-checked the day-2 proof")
	require.NoError(t, err)
	require.Equal(t, "RESOLVED", done.Status)
	_, err = gs.ResolveReviewRequirement(ctx, sc.tenantID, next.run.RunID, marked[0].RequirementID, "reviewer-2", "again")
	require.ErrorIs(t, err, domain.ErrReviewRequirementResolved)

	status, err = gs.PeriodReconciliationStatus(ctx, sc.tenantID, sc.leID, "2026-11-01", "2026-12-31")
	require.NoError(t, err)
	for _, a := range status {
		if a.BankAccountID == sc.acctID {
			require.Empty(t, a.ReviewRequiredRunIDs, "resolved requirements no longer block")
		}
	}

	// Database backstop: append-only, and the resolver rule holds for any writer.
	exec := func(sql string, args ...any) error { _, err := testPool.Exec(ctx, sql, args...); return err }
	require.Error(t, exec(`DELETE FROM run_review_requirements WHERE requirement_id=$1`, marked[0].RequirementID))
	require.Error(t, exec(`UPDATE run_review_requirements SET reason='x' WHERE requirement_id=$1`, marked[0].RequirementID))
}

func TestSupersession_NoDownstreamWhenNothingRelied(t *testing.T) {
	sc := certifiedRun(t) // no later runs at all
	gs := governedStore()
	ctx := context.Background()
	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	_, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-1", true, "ok", newCorr())
	require.NoError(t, err)
	res, err := gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-1", newCorr())
	require.NoError(t, err)
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM run_review_requirements WHERE caused_by_request_id=$1`, q.RequestID).Scan(&n))
	require.Zero(t, n)
	// An idempotent retry of execute does not duplicate anything.
	_, err = gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-1", newCorr())
	require.NoError(t, err)
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM run_review_requirements WHERE caused_by_request_id=$1`, q.RequestID).Scan(&n))
	require.Zero(t, n)
	_ = res
}

// A later CERTIFIED run that merely carried the item forward (approved, not yet cleared) relied on it too.
func TestSupersession_MarksRunsThatCarriedAnItemForward(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	sc.outstanding(t)
	require.NoError(t, sc.certify())

	carry := sc.nextDay(t, "2026-12-02")
	carry.freezeWith(t, "13500", "13800")
	require.NoError(t, carry.certify(), "the cheque is still outstanding: carried forward")

	gs := governedStore()
	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	_, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-1", true, "ok", newCorr())
	require.NoError(t, err)
	_, err = gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-1", newCorr())
	require.NoError(t, err)

	marked, err := gs.ListReviewRequirements(ctx, sc.tenantID, carry.run.RunID)
	require.NoError(t, err)
	require.Len(t, marked, 1)
}
