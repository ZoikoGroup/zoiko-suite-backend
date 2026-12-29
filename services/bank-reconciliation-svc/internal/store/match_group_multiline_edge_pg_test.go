//go:build integration

package store_test

// BR-03b1 edge cases beyond the core behaviour: each rule tested on its own,
// the limits, concurrency between decisions, event payloads and the shapes
// existing API clients rely on.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// The population rule on its own (same source, so the source rule cannot be
// the one refusing): a line that arrived after the freeze is not in the run's
// frozen population, so it cannot be grouped with one that is.
func TestMultiLine_LateLineIsNotInTheFrozenPopulation(t *testing.T) {
	ctx := context.Background()
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	run := mustRun(t, tenantID, leID, acctID, date, "creator-1")
	frozen := seedLineInCurrency(t, tenantID, leID, acctID, date, "EUR", exact.Must("6")).StatementLineID
	_, _, err := testStore.FreezePopulation(ctx, tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil)
	require.NoError(t, err)
	late := seedLineInCurrency(t, tenantID, leID, acctID, date, "EUR", exact.Must("4")).StatementLineID
	_, err = testStore.ProposeMatchGroup(svcCtx(tenantID), tenantID, []string{frozen, late},
		[]domain.MatchGroupRef{jref(uuid.New().String(), "10")}, "maker-1")
	require.ErrorIs(t, err, domain.ErrMatchGroupLinesIncompatible)
}

// The source rule on its own: neither line is in any frozen population, so the
// population rule cannot be the one refusing. Lines from this service's own
// register, or from different BNK-03 statements, are not one bank side; two
// lines of the same BNK-03 statement are.
func TestMultiLine_SourceMustBeTheSame(t *testing.T) {
	setSource := func(t *testing.T, line, system, statement string) {
		t.Helper()
		var stmt any
		if statement != "" {
			stmt = statement
		}
		_, err := testPool.Exec(context.Background(),
			`UPDATE statement_lines SET source_system = $2, source_statement_id = $3 WHERE statement_line_id = $1`, line, system, stmt)
		require.NoError(t, err)
	}
	const bnk03 = "banking-connector-svc"

	f := newMG(t)
	register, projected := f.line(t, "5.00"), f.line(t, "5.00")
	setSource(t, projected, bnk03, "stmt-a")
	_, err := f.propose(t, []string{register, projected}, jref(uuid.New().String(), "10"))
	require.ErrorIs(t, err, domain.ErrMatchGroupLinesIncompatible, "a register line and a BNK-03 line")

	g := newMG(t)
	a, b := g.line(t, "5.00"), g.line(t, "5.00")
	setSource(t, a, bnk03, "stmt-a")
	setSource(t, b, bnk03, "stmt-b")
	_, err = g.propose(t, []string{a, b}, jref(uuid.New().String(), "10"))
	require.ErrorIs(t, err, domain.ErrMatchGroupLinesIncompatible, "two different BNK-03 statements")

	same := newMG(t)
	c, d := same.line(t, "5.00"), same.line(t, "5.00")
	setSource(t, c, bnk03, "stmt-a")
	setSource(t, d, bnk03, "stmt-a")
	_, err = same.propose(t, []string{c, d}, jref(uuid.New().String(), "10"))
	require.NoError(t, err, "two lines of one BNK-03 statement are one bank side")
}

// Lines against different GL cash accounts are not one bank side.
func TestMultiLine_DifferentCashAccountsAreRefused(t *testing.T) {
	f := newMG(t)
	l1, l2 := f.line(t, "5.00"), f.line(t, "5.00")
	_, err := testPool.Exec(context.Background(), `UPDATE statement_lines SET gl_cash_account_code = '1100' WHERE statement_line_id = $1`, l2)
	require.NoError(t, err)
	_, err = f.propose(t, []string{l1, l2}, jref(uuid.New().String(), "10"))
	require.ErrorIs(t, err, domain.ErrMatchGroupLinesIncompatible)
}

// The limits are inclusive: exactly 50 lines and exactly 10 counterparts work.
func TestMultiLine_BoundaryLimits(t *testing.T) {
	f := newMG(t)
	lines := make([]string, domain.MaxMatchGroupLines)
	for i := range lines {
		lines[i] = f.line(t, "1.00")
	}
	g, err := f.propose(t, lines, jref(uuid.New().String(), "50"))
	require.NoError(t, err)
	require.Len(t, g.BankItems, domain.MaxMatchGroupLines)

	g2 := newMG(t)
	a, b := g2.line(t, "10.00"), g2.line(t, "10.00")
	refs := make([]domain.MatchGroupRef, domain.MaxMatchJournals)
	for i := range refs {
		refs[i] = jref(uuid.New().String(), "2")
	}
	grp, err := g2.propose(t, []string{a, b}, refs...)
	require.NoError(t, err)
	require.Len(t, grp.BookItems, domain.MaxMatchJournals)
}

// An all-outflow group, and a netting group (credits and debits that total the
// same as the counterparts, here zero), are valid: matching is on the exact
// total, not on every line having the same sign.
func TestMultiLine_NegativeAndNettingTotals(t *testing.T) {
	f := newMG(t)
	g, err := f.propose(t, []string{f.line(t, "-30.00"), f.line(t, "-70.00")}, jref(uuid.New().String(), "-100"))
	require.NoError(t, err)
	require.Equal(t, "-100", g.BankTotal.String())

	n := newMG(t)
	g, err = n.propose(t, []string{n.line(t, "25.00"), n.line(t, "-25.00")}, jref(uuid.New().String(), "0"))
	require.NoError(t, err)
	require.Equal(t, "0", g.BankTotal.String())
}

// A confirm racing a reject on one group: exactly one decision lands, the
// other is refused as a bad transition, and the lines end consistent with it.
func TestMultiLine_ConfirmRacingRejectOneWins(t *testing.T) {
	f := newMG(t)
	l1, l2 := f.line(t, "1.00"), f.line(t, "1.00")
	g, err := f.propose(t, []string{l1, l2}, jref(uuid.New().String(), "2"))
	require.NoError(t, err)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, errs[0] = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1")
	}()
	go func() {
		defer wg.Done()
		<-start
		_, errs[1] = testStore.RejectMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-2", "wrong")
	}()
	close(start)
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, domain.ErrInvalidTransition):
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	require.Equal(t, 1, won)
	got, err := testStore.GetMatchGroup(f.ctx, f.tenantID, g.MatchGroupID)
	require.NoError(t, err)
	want := map[domain.MatchGroupStatus]string{domain.MatchGroupConfirmed: "MATCHED", domain.MatchGroupRejected: "EXCEPTION"}[got.Status]
	require.Equal(t, []string{want, want}, f.statuses(t, l1, l2), "the lines follow the group that won")
}

// Deterministic version of the race: an outside transaction holds the group's
// lock and then rejects it. A confirm queued behind that lock must wait for it
// and see the final state (REJECTED: a clean invalid transition); had it read
// the group before the lock cleared it would find its lines already moved and
// report the group as inconsistent instead.
func TestMultiLine_DecisionWaitsForTheGroupLock(t *testing.T) {
	f := newMG(t)
	l1, l2 := f.line(t, "1.00"), f.line(t, "1.00")
	g, err := f.propose(t, []string{l1, l2}, jref(uuid.New().String(), "2"))
	require.NoError(t, err)

	ctx := context.Background()
	ext, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = ext.Rollback(ctx) }()
	_, err = ext.Exec(ctx, `SELECT 1 FROM bank_match_groups WHERE match_group_id = $1 FOR UPDATE`, g.MatchGroupID)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the decision must wait for the group lock, finished with %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	_, err = ext.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION' WHERE statement_line_id = ANY($1::uuid[])`, []string{l1, l2})
	require.NoError(t, err)
	_, err = ext.Exec(ctx, `UPDATE bank_match_groups SET status = 'REJECTED', decided_by_principal_id = 'checker-2',
		decided_at = now(), decision_reason = 'outside' WHERE match_group_id = $1`, g.MatchGroupID)
	require.NoError(t, err)
	require.NoError(t, ext.Commit(ctx))

	select {
	case err := <-done:
		require.ErrorIs(t, err, domain.ErrInvalidTransition)
	case <-time.After(10 * time.Second):
		t.Fatal("the decision never finished after the lock was released")
	}
}

// Events: the group announces every line once; each member line also gets the
// per-line facts existing consumers already read.
func TestMultiLine_EventPayloads(t *testing.T) {
	f := newMG(t)
	l1, l2, j := f.line(t, "6.00"), f.line(t, "4.00"), uuid.New().String()
	g, err := f.propose(t, []string{l1, l2}, jref(j, "10"))
	require.NoError(t, err)
	_, err = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1")
	require.NoError(t, err)

	var payload string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE '%match-group.confirmed'`, f.tenantID, g.MatchGroupID).Scan(&payload))
	require.Contains(t, payload, l1)
	require.Contains(t, payload, l2)
	require.Contains(t, payload, `"statement_line_ids"`)
	require.NotContains(t, payload, `"statement_line_id":`, "the single id is only for single-line groups")
	for _, l := range []string{l1, l2} {
		require.Equal(t, 1, f.events(t, l, "reconciliation.matched"), "per-line fact for %s", l)
	}
	require.NoError(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, l1, "wrong", "reviewer-1"))
	for _, l := range []string{l1, l2} {
		require.Equal(t, 1, f.events(t, l, "exception.raised"), "per-line fact for %s", l)
	}
}

// API compatibility: a single-line match is unchanged (no matched_journal_ids
// is added), and after a multi-line group is reversed the journal lookup no
// longer reports its lines as claiming the journal.
func TestMultiLine_ExistingAPIShapesAreUnchanged(t *testing.T) {
	f := newMG(t)
	single, j := f.line(t, "9.00"), uuid.New().String()
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, single, j, "matcher-1"))
	line, err := testStore.GetStatementLine(f.ctx, single)
	require.NoError(t, err)
	require.Equal(t, j, *line.MatchedJournalID)
	require.Empty(t, line.MatchedJournalIDs, "a single-journal match must not grow a matched_journal_ids list")

	l1, l2, jg := f.line(t, "6.00"), f.line(t, "4.00"), uuid.New().String()
	g, err := f.propose(t, []string{l1, l2}, jref(jg, "10"))
	require.NoError(t, err)
	_, err = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	found, err := testStore.ListStatementLines(f.ctx, domain.ListStatementLinesFilter{TenantID: f.tenantID, JournalIDs: []string{jg}})
	require.NoError(t, err)
	require.Len(t, found, 2)
	_, err = testStore.ReverseMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "reviewer-1", "wrong")
	require.NoError(t, err)
	found, err = testStore.ListStatementLines(f.ctx, domain.ListStatementLinesFilter{TenantID: f.tenantID, JournalIDs: []string{jg}})
	require.NoError(t, err)
	require.Empty(t, found, "a reversed group no longer claims its journal")
	line, err = testStore.GetStatementLine(f.ctx, l1)
	require.NoError(t, err)
	require.Empty(t, line.MatchedJournalIDs)
}

// A reject or reverse needs a real reason; a bad one changes nothing.
func TestMultiLine_DecisionsNeedAReason(t *testing.T) {
	f := newMG(t)
	l1, l2 := f.line(t, "1.00"), f.line(t, "1.00")
	g, err := f.propose(t, []string{l1, l2}, jref(uuid.New().String(), "2"))
	require.NoError(t, err)
	for _, reason := range []string{"", "   ", string(make([]byte, 501))} {
		_, err = testStore.RejectMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1", reason)
		require.ErrorIs(t, err, domain.ErrMatchGroupReasonInvalid)
	}
	require.Equal(t, []string{"PENDING_CONFIRMATION", "PENDING_CONFIRMATION"}, f.statuses(t, l1, l2))
}
