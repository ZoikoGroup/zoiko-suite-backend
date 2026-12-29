//go:build integration

package store_test

// BR-03b1: multi-line match groups (ZS-CONTROL-001 §10 "Many-to-one /
// one-to-many: support split payments, consolidated receipts, fees and
// settlements with explicit allocation"), within one day's frozen population:
// every line and every counterpart used in full, proposed and decided as one.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func jref(id, amount string) domain.MatchGroupRef {
	return domain.MatchGroupRef{RefType: domain.MatchRefJournal, RefID: id, Amount: exact.Must(amount)}
}

func (f *mgFixture) propose(t *testing.T, lines []string, refs ...domain.MatchGroupRef) (*domain.MatchGroup, error) {
	t.Helper()
	return testStore.ProposeMatchGroup(f.ctx, f.tenantID, lines, refs, "maker-1")
}

func (f *mgFixture) statuses(t *testing.T, lines ...string) []string {
	t.Helper()
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = f.lineStatus(t, l)
	}
	return out
}

// One deposit journal, two bank credits the same day.
func TestMultiLine_OneJournalTwoLines_ProposeConfirm(t *testing.T) {
	f := newMG(t)
	l1, l2, j := f.line(t, "6000.00"), f.line(t, "4000.00"), uuid.New().String()
	g, err := f.propose(t, []string{l1, l2}, jref(j, "10000"))
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupProposed, g.Status)
	require.Len(t, g.BankItems, 2)
	require.Equal(t, "10000", g.BankTotal.String())
	require.Equal(t, "10000", g.BookTotal.String())
	require.Equal(t, []string{"PENDING_CONFIRMATION", "PENDING_CONFIRMATION"}, f.statuses(t, l1, l2))
	require.Equal(t, 1, f.events(t, g.MatchGroupID, "match-group.created"))

	_, err = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "maker-1")
	require.ErrorIs(t, err, domain.ErrMatchSelfConfirmation)
	g, err = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupConfirmed, g.Status)
	require.Equal(t, "checker-1", *g.DecidedByPrincipalID)
	require.Equal(t, []string{"MATCHED", "MATCHED"}, f.statuses(t, l1, l2))
	require.Equal(t, 1, f.events(t, g.MatchGroupID, "match-group.confirmed"))

	// Every member line reports the journal it claims (API compatibility).
	for _, l := range []string{l1, l2} {
		line, err := testStore.GetStatementLine(f.ctx, l)
		require.NoError(t, err)
		require.Equal(t, []string{j}, line.MatchedJournalIDs)
	}
}

// Card settlement: gross and fee lines against two sales batches and a fee
// journal (mixed signs).
func TestMultiLine_ManyToMany(t *testing.T) {
	f := newMG(t)
	gross, fee := f.line(t, "1000.00"), f.line(t, "-20.00")
	g, err := f.propose(t, []string{gross, fee},
		jref(uuid.New().String(), "600"), jref(uuid.New().String(), "400"), jref(uuid.New().String(), "-20"))
	require.NoError(t, err)
	require.Len(t, g.BookItems, 3)
	require.Equal(t, "980", g.BankTotal.String())
}

// Exact: a difference of 0.01 is refused and nothing changes.
func TestMultiLine_TotalsMustAgreeExactly(t *testing.T) {
	f := newMG(t)
	l1, l2 := f.line(t, "6000.00"), f.line(t, "4000.00")
	_, err := f.propose(t, []string{l1, l2}, jref(uuid.New().String(), "9999.99"))
	require.ErrorIs(t, err, domain.ErrMatchGroupTotalsDiffer)
	require.Equal(t, []string{"UNMATCHED", "UNMATCHED"}, f.statuses(t, l1, l2))
	require.Empty(t, f.groups(t, domain.MatchGroupFilter{StatementLineID: l1}))
}

// Only one day's bank side of one account can be grouped.
func TestMultiLine_IncompatibleLinesAreRefused(t *testing.T) {
	f := newMG(t)
	base := f.line(t, "10.00")
	otherAccount := seedLineInCurrency(t, f.tenantID, f.leID, newAcct(), f.date, "EUR", exact.Must("10")).StatementLineID
	otherCurrency := seedLineInCurrency(t, f.tenantID, f.leID, f.acctID, f.date, "USD", exact.Must("10")).StatementLineID
	otherDate := seedLineInCurrency(t, f.tenantID, f.leID, f.acctID, "2026-12-01", "EUR", exact.Must("10")).StatementLineID
	for name, other := range map[string]string{"bank account": otherAccount, "currency": otherCurrency, "statement date": otherDate} {
		t.Run(name, func(t *testing.T) {
			_, err := f.propose(t, []string{base, other}, jref(uuid.New().String(), "20"))
			require.ErrorIs(t, err, domain.ErrMatchGroupLinesIncompatible)
			require.Equal(t, []string{"UNMATCHED", "UNMATCHED"}, f.statuses(t, base, other))
		})
	}
}

// A line in a frozen run and one outside it (or in a different source) are
// not one population: refused.
func TestMultiLine_LinesMustShareTheFrozenPopulation(t *testing.T) {
	tenantID, leID, acctID, date := newTenant(), newLE(), newAcct(), "2026-11-30"
	ctx := svcCtx(tenantID)
	run := bnk03Run(t, tenantID, leID, acctID, date)
	projected := lineIn("EUR", "6000")
	_, err := freezeBNK03(t, tenantID, run, bnk03Bank("EUR", "0", projected))
	require.NoError(t, err)
	register := seedLineInCurrency(t, tenantID, leID, acctID, date, "EUR", exact.Must("4000")).StatementLineID
	_, err = testStore.ProposeMatchGroup(ctx, tenantID, []string{projected.LineID, register}, []domain.MatchGroupRef{jref(uuid.New().String(), "10000")}, "maker-1")
	require.ErrorIs(t, err, domain.ErrMatchGroupLinesIncompatible)
}

// Request shape: at least two distinct lines, distinct counterparts of one
// type, within the limits.
func TestMultiLine_RequestShape(t *testing.T) {
	f := newMG(t)
	l1, l2 := f.line(t, "1.00"), f.line(t, "1.00")
	j := uuid.New().String()
	many := make([]string, domain.MaxMatchGroupLines+1)
	for i := range many {
		many[i] = uuid.New().String()
	}
	tooManyRefs := make([]domain.MatchGroupRef, domain.MaxMatchJournals+1)
	for i := range tooManyRefs {
		tooManyRefs[i] = jref(uuid.New().String(), "0")
	}
	for name, c := range map[string]struct {
		lines []string
		refs  []domain.MatchGroupRef
	}{
		"one line":           {[]string{l1}, []domain.MatchGroupRef{jref(j, "1")}},
		"duplicate line":     {[]string{l1, l1}, []domain.MatchGroupRef{jref(j, "2")}},
		"no counterpart":     {[]string{l1, l2}, nil},
		"duplicate journal":  {[]string{l1, l2}, []domain.MatchGroupRef{jref(j, "1"), jref(j, "1")}},
		"too many lines":     {many, []domain.MatchGroupRef{jref(j, "1")}},
		"too many journals":  {[]string{l1, l2}, tooManyRefs},
		"mixed counterparts": {[]string{l1, l2}, []domain.MatchGroupRef{jref(j, "1"), {RefType: domain.MatchRefCanonicalTxn, RefID: "t-1", Amount: exact.Must("1")}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.propose(t, c.lines, c.refs...)
			require.ErrorIs(t, err, domain.ErrInvalidMatchGroupRequest)
		})
	}
	require.Equal(t, []string{"UNMATCHED", "UNMATCHED"}, f.statuses(t, l1, l2))

	_, err := f.propose(t, []string{l1, uuid.New().String()}, jref(j, "2"))
	require.ErrorIs(t, err, domain.ErrStatementLineNotFound)
}

// A line already matched or pending, or a counterpart already claimed, is
// refused; the group's other lines are left exactly as they were.
func TestMultiLine_ClaimedLinesAndCounterpartsAreRefused(t *testing.T) {
	f := newMG(t)
	l1, l2, l3 := f.line(t, "5.00"), f.line(t, "5.00"), f.line(t, "5.00")
	jTaken := uuid.New().String()
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, l3, jTaken, "matcher-1"))

	_, err := f.propose(t, []string{l1, l3}, jref(uuid.New().String(), "10"))
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	_, err = f.propose(t, []string{l1, l2}, jref(jTaken, "5"), jref(uuid.New().String(), "5"))
	require.ErrorIs(t, err, domain.ErrCounterpartAlreadyMatched)
	require.Equal(t, []string{"UNMATCHED", "UNMATCHED"}, f.statuses(t, l1, l2))
}

// Two proposals racing for a shared line, or a shared journal: one wins.
func TestMultiLine_ConcurrentProposalsOneWins(t *testing.T) {
	for _, shared := range []string{"line", "journal"} {
		t.Run(shared, func(t *testing.T) {
			f := newMG(t)
			a, b, c, d := f.line(t, "1.00"), f.line(t, "1.00"), f.line(t, "1.00"), f.line(t, "1.00")
			j1, j2 := uuid.New().String(), uuid.New().String()
			reqs := [][]string{{a, b}, {b, c}}
			refs := [][]domain.MatchGroupRef{{jref(j1, "2")}, {jref(j2, "2")}}
			if shared == "journal" {
				reqs = [][]string{{a, b}, {c, d}}
				refs = [][]domain.MatchGroupRef{{jref(j1, "2")}, {jref(j1, "2")}}
			}
			var wg sync.WaitGroup
			errs := make([]error, 2)
			start := make(chan struct{})
			for i := range reqs {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					_, errs[i] = testStore.ProposeMatchGroup(f.ctx, f.tenantID, reqs[i], refs[i], "maker-1")
				}(i)
			}
			close(start)
			wg.Wait()
			won := 0
			for _, err := range errs {
				switch {
				case err == nil:
					won++
				case errors.Is(err, domain.ErrInvalidTransition), errors.Is(err, domain.ErrCounterpartAlreadyMatched):
				default:
					t.Fatalf("unexpected error: %v", err)
				}
			}
			require.Equal(t, 1, won)
		})
	}
}

// Reject and reverse act on the whole group, keep it with the reason, put
// every line back in the exception queue and release the counterparts.
func TestMultiLine_RejectAndReverseTheWholeGroup(t *testing.T) {
	f := newMG(t)
	l1, l2, j := f.line(t, "3.00"), f.line(t, "7.00"), uuid.New().String()
	g, err := f.propose(t, []string{l1, l2}, jref(j, "10"))
	require.NoError(t, err)
	g, err = testStore.RejectMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1", "wrong deposit slip")
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupRejected, g.Status)
	require.Equal(t, []string{"EXCEPTION", "EXCEPTION"}, f.statuses(t, l1, l2))
	line, err := testStore.GetStatementLine(f.ctx, l2)
	require.NoError(t, err)
	require.Equal(t, "wrong deposit slip", *line.ExceptionReason)
	require.Equal(t, 1, f.events(t, g.MatchGroupID, "match-group.rejected"))

	g2, err := f.propose(t, []string{l1, l2}, jref(j, "10"))
	require.NoError(t, err, "the rejection released the journal and the lines")
	_, err = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g2.MatchGroupID, "checker-1")
	require.NoError(t, err)
	g2, err = testStore.ReverseMatchGroup(f.ctx, f.tenantID, g2.MatchGroupID, "reviewer-1", "slip belonged to another account")
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupReversed, g2.Status)
	require.Equal(t, "slip belonged to another account", *g2.ReversalReason)
	require.Equal(t, []string{"EXCEPTION", "EXCEPTION"}, f.statuses(t, l1, l2))
	require.Len(t, f.groups(t, domain.MatchGroupFilter{StatementLineID: l1}), 2, "both groups are kept")

	_, err = testStore.ReverseMatchGroup(f.ctx, f.tenantID, g2.MatchGroupID, "reviewer-1", "again")
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	_, err = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1")
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	_, err = testStore.RejectMatchGroup(f.ctx, f.tenantID, uuid.New().String(), "checker-1", "x")
	require.ErrorIs(t, err, domain.ErrMatchGroupNotFound)
}

// The per-line commands on a member line act on the whole group (unmatch,
// reject); confirming one line alone is refused.
func TestMultiLine_LineCommandsOnAMemberLine(t *testing.T) {
	f := newMG(t)
	l1, l2, j := f.line(t, "2.00"), f.line(t, "8.00"), uuid.New().String()
	g, err := f.propose(t, []string{l1, l2}, jref(j, "10"))
	require.NoError(t, err)

	_, err = testStore.ConfirmMatch(f.ctx, f.tenantID, l1, "checker-1")
	require.ErrorIs(t, err, domain.ErrMatchGroupUseGroupEndpoint)
	require.Equal(t, []string{"PENDING_CONFIRMATION", "PENDING_CONFIRMATION"}, f.statuses(t, l1, l2))

	require.NoError(t, testStore.RejectProposedMatch(f.ctx, f.tenantID, l1, "not ours", "checker-1"))
	require.Equal(t, []string{"EXCEPTION", "EXCEPTION"}, f.statuses(t, l1, l2))
	got, err := testStore.GetMatchGroup(f.ctx, f.tenantID, g.MatchGroupID)
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupRejected, got.Status)

	g, err = f.propose(t, []string{l1, l2}, jref(j, "10"))
	require.NoError(t, err)
	_, err = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	require.NoError(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, l2, "split was wrong", "reviewer-1"))
	require.Equal(t, []string{"EXCEPTION", "EXCEPTION"}, f.statuses(t, l1, l2), "a part of a group can't stay matched")
	got, err = testStore.GetMatchGroup(f.ctx, f.tenantID, g.MatchGroupID)
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupReversed, got.Status)
	require.Equal(t, 1, f.events(t, g.MatchGroupID, "match-group.reversed"))
}

// A member line that changed state behind the group's back makes the group
// inconsistent: confirming it is refused and changes nothing.
func TestMultiLine_ConfirmRefusesAnInconsistentGroup(t *testing.T) {
	f := newMG(t)
	l1, l2 := f.line(t, "1.00"), f.line(t, "1.00")
	g, err := f.propose(t, []string{l1, l2}, jref(uuid.New().String(), "2"))
	require.NoError(t, err)
	_, err = testPool.Exec(context.Background(), `UPDATE statement_lines SET status = 'EXCEPTION' WHERE statement_line_id = $1`, l2)
	require.NoError(t, err)
	_, err = testStore.ConfirmMatchGroup(f.ctx, f.tenantID, g.MatchGroupID, "checker-1")
	require.ErrorIs(t, err, domain.ErrMatchGroupMissing)
	require.Equal(t, "PENDING_CONFIRMATION", f.lineStatus(t, l1), "rolled back")
	got, err := testStore.GetMatchGroup(f.ctx, f.tenantID, g.MatchGroupID)
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupProposed, got.Status)
}

// Another tenant can't see or decide the group.
func TestMultiLine_TenantIsolation(t *testing.T) {
	a, b := newMG(t), newMG(t)
	g, err := a.propose(t, []string{a.line(t, "1.00"), a.line(t, "1.00")}, jref(uuid.New().String(), "2"))
	require.NoError(t, err)
	_, err = testStore.ConfirmMatchGroup(b.ctx, b.tenantID, g.MatchGroupID, "checker-1")
	require.ErrorIs(t, err, domain.ErrMatchGroupNotFound)
	_, err = testStore.ProposeMatchGroup(b.ctx, b.tenantID, []string{a.line(t, "1.00"), b.line(t, "1.00")}, []domain.MatchGroupRef{jref(uuid.New().String(), "2")}, "maker-1")
	require.ErrorIs(t, err, domain.ErrStatementLineNotFound, "another tenant's line doesn't exist here")
}

// reconciliation-intelligence-svc's "already claimed" lookup finds every
// member line by the group's journal.
func TestMultiLine_JournalLookupFindsMemberLines(t *testing.T) {
	f := newMG(t)
	l1, l2, j := f.line(t, "6.00"), f.line(t, "4.00"), uuid.New().String()
	_, err := f.propose(t, []string{l1, l2}, jref(j, "10"))
	require.NoError(t, err)
	got, err := testStore.ListStatementLines(f.ctx, domain.ListStatementLinesFilter{TenantID: f.tenantID, JournalIDs: []string{j}})
	require.NoError(t, err)
	ids := []string{}
	for _, l := range got {
		ids = append(ids, l.StatementLineID)
		require.Equal(t, []string{j}, l.ProposedJournalIDs)
	}
	require.ElementsMatch(t, []string{l1, l2}, ids)
}

// Certification counts every journal of a confirmed multi-line group, and the
// balance proof passes: the deposit is fully explained.
func TestMultiLine_CertificationCountsTheGroup(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	l1, l2 := lineIn("EUR", "6000"), lineIn("EUR", "4000")
	j := uuid.New().String()
	b := book(bookItem(j, "10000"))
	_, _, err := testStore.FreezePopulation(context.Background(), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(),
		withGL(b, sc.date, "EUR", glOf("0", b)), bnk03Bank("EUR", "0", l1, l2))
	require.NoError(t, err)
	g, err := testStore.ProposeMatchGroup(sc.ctx, sc.tenantID, []string{l1.LineID, l2.LineID}, []domain.MatchGroupRef{jref(j, "10000")}, "maker-1")
	require.NoError(t, err)
	require.ErrorIs(t, sc.certify(), domain.ErrMaterialResidualBlocked, "a proposed group explains nothing yet")
	_, err = testStore.ConfirmMatchGroup(sc.ctx, sc.tenantID, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	require.NoError(t, sc.certify())
}
