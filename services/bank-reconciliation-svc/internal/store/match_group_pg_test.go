//go:build integration

package store_test

// BR-03a: every match is a BankMatchGroup (Banking spec §5 "BNK-05 —
// exact/partial/manual match and evidence"; ZS-CONTROL-001 MatchResult). A
// journal or transaction is in at most one live group, so one book entry can
// never explain two bank lines; a correction is a reversal kept as history.

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

type mgFixture struct {
	tenantID, leID, acctID, date string
	ctx                          context.Context
}

func newMG(t *testing.T) *mgFixture {
	t.Helper()
	tenantID := newTenant()
	return &mgFixture{tenantID: tenantID, leID: newLE(), acctID: newAcct(), date: "2026-11-30", ctx: svcCtx(tenantID)}
}

func (f *mgFixture) line(t *testing.T, amount string) string {
	t.Helper()
	return seedLineInCurrency(t, f.tenantID, f.leID, f.acctID, f.date, "EUR", exact.Must(amount)).StatementLineID
}

func (f *mgFixture) groups(t *testing.T, filter domain.MatchGroupFilter) []domain.MatchGroup {
	t.Helper()
	gs, err := testStore.ListMatchGroups(f.ctx, f.tenantID, filter)
	require.NoError(t, err)
	return gs
}

func (f *mgFixture) lineStatus(t *testing.T, id string) string {
	t.Helper()
	l, err := testStore.GetStatementLine(f.ctx, id)
	require.NoError(t, err)
	return string(l.Status)
}

func (f *mgFixture) events(t *testing.T, aggregateID, fact string) int {
	t.Helper()
	var n int
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE '%' || $3`,
		f.tenantID, aggregateID, fact).Scan(&n))
	return n
}

// A direct match is a group: one line, one journal, explicit amounts, who
// decided it, and an event.
func TestMatchGroup_DirectMatchIsAGroup(t *testing.T) {
	f := newMG(t)
	l, j := f.line(t, "500.00"), uuid.New().String()
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, l, j, "matcher-1"))

	gs := f.groups(t, domain.MatchGroupFilter{StatementLineID: l})
	require.Len(t, gs, 1)
	g := gs[0]
	require.Equal(t, domain.MatchGroupConfirmed, g.Status)
	require.Equal(t, domain.MatchMethodDirect, g.Method)
	require.Equal(t, "matcher-1", *g.DecidedByPrincipalID)
	require.Equal(t, "500", g.BankTotal.String())
	require.Equal(t, "0", g.Difference.String())
	require.Equal(t, []domain.MatchGroupBankItem{{StatementLineID: l, Amount: exact.Must("500"), Active: true}}, g.BankItems)
	require.Equal(t, []domain.MatchGroupBookItem{{RefType: domain.MatchRefJournal, RefID: j, Amount: exact.Must("500"), Active: true}}, g.BookItems)

	got, err := testStore.GetMatchGroup(f.ctx, f.tenantID, g.MatchGroupID)
	require.NoError(t, err)
	require.Equal(t, g.MatchGroupID, got.MatchGroupID)
	require.Len(t, f.groups(t, domain.MatchGroupFilter{JournalID: strings.ToUpper(j)}), 1, "journal ids compare case-insensitively")
	require.Equal(t, 1, f.events(t, g.MatchGroupID, "match-group.created"))
}

// The defect BR-03a fixes: one journal explaining two bank lines. Every path
// refuses the second claim; the second line is left exactly as it was.
func TestMatchGroup_OneCounterpartCannotExplainTwoLines(t *testing.T) {
	f := newMG(t)
	l1, l2 := f.line(t, "500.00"), f.line(t, "500.00")
	j := uuid.New().String()
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, l1, j, "matcher-1"))

	for name, claim := range map[string]func() error{
		"direct": func() error { return testStore.MatchStatementLine(f.ctx, f.tenantID, l2, j, "matcher-2") },
		"upper-case id": func() error {
			return testStore.MatchStatementLine(f.ctx, f.tenantID, l2, strings.ToUpper(j), "matcher-2")
		},
		"proposal": func() error { return testStore.ProposeMatch(f.ctx, f.tenantID, l2, j, "maker-2") },
		"many-to-one member": func() error {
			return testStore.ProposeMultiMatch(f.ctx, f.tenantID, l2, []domain.JournalAllocation{
				{JournalID: j, NetAmount: exact.Must("250")}, {JournalID: uuid.New().String(), NetAmount: exact.Must("250")}}, "maker-2")
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, claim(), domain.ErrCounterpartAlreadyMatched)
			require.Equal(t, "UNMATCHED", f.lineStatus(t, l2), "the refused line must be untouched")
			require.Empty(t, f.groups(t, domain.MatchGroupFilter{StatementLineID: l2}))
		})
	}

	// Canonical transactions too; a journal and a transaction with the same
	// text are different counterparts.
	l3, l4 := f.line(t, "70.00"), f.line(t, "70.00")
	txn := "txn-" + uuid.New().String()[:8]
	require.NoError(t, testStore.MatchStatementLineWithCanonical(f.ctx, f.tenantID, l3, txn, "matcher-1"))
	require.ErrorIs(t, testStore.MatchStatementLineWithCanonical(f.ctx, f.tenantID, l4, txn, "matcher-1"), domain.ErrCounterpartAlreadyMatched)
	require.ErrorIs(t, testStore.ProposeMatchWithCanonical(f.ctx, f.tenantID, l4, txn, "maker-1"), domain.ErrCounterpartAlreadyMatched)
}

// A pending proposal reserves its journal; rejecting it releases it, and the
// rejection is kept with its reason.
func TestMatchGroup_ProposalReservesUntilRejected(t *testing.T) {
	f := newMG(t)
	l1, l2, j := f.line(t, "80.00"), f.line(t, "80.00"), uuid.New().String()
	require.NoError(t, testStore.ProposeMatch(f.ctx, f.tenantID, l1, j, "maker-1"))
	require.ErrorIs(t, testStore.MatchStatementLine(f.ctx, f.tenantID, l2, j, "matcher-1"), domain.ErrCounterpartAlreadyMatched)

	require.NoError(t, testStore.RejectProposedMatch(f.ctx, f.tenantID, l1, "wrong customer", "checker-1"))
	g := f.groups(t, domain.MatchGroupFilter{StatementLineID: l1})[0]
	require.Equal(t, domain.MatchGroupRejected, g.Status)
	require.Equal(t, "wrong customer", *g.DecisionReason)
	require.False(t, g.BookItems[0].Active)
	require.Equal(t, 1, f.events(t, g.MatchGroupID, "match-group.rejected"))

	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, l2, j, "matcher-1"), "the rejected proposal released the journal")
}

// Concurrent claims of one journal by different lines: exactly one wins.
func TestMatchGroup_ConcurrentClaimsOneWins(t *testing.T) {
	f := newMG(t)
	j := uuid.New().String()
	const n = 6
	lines := make([]string, n)
	for i := range lines {
		lines[i] = f.line(t, "10.00")
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := range lines {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = testStore.MatchStatementLine(f.ctx, f.tenantID, lines[i], j, "matcher-1")
		}(i)
	}
	close(start)
	wg.Wait()
	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, domain.ErrCounterpartAlreadyMatched):
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	require.Equal(t, 1, won)
	require.Len(t, f.groups(t, domain.MatchGroupFilter{JournalID: j}), 1)
}

// Unmatch is a reversal: the old group is kept with who and why, the
// counterpart is released, and a re-match is a new group. Reversing twice is
// refused.
func TestMatchGroup_UnmatchKeepsHistory(t *testing.T) {
	f := newMG(t)
	l, j1, j2 := f.line(t, "42.00"), uuid.New().String(), uuid.New().String()
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, l, j1, "matcher-1"))
	require.NoError(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, l, "matched to the wrong invoice", "reviewer-1"))
	require.ErrorIs(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, l, "again", "reviewer-1"), domain.ErrInvalidTransition)
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, l, j2, "matcher-2"))

	gs := f.groups(t, domain.MatchGroupFilter{StatementLineID: l})
	require.Len(t, gs, 2, "both matches are kept")
	var reversed, live domain.MatchGroup
	for _, g := range gs {
		if g.Status == domain.MatchGroupReversed {
			reversed = g
		} else {
			live = g
		}
	}
	require.Equal(t, j1, reversed.BookItems[0].RefID)
	require.Equal(t, "reviewer-1", *reversed.ReversedByPrincipalID)
	require.Equal(t, "matched to the wrong invoice", *reversed.ReversalReason)
	require.Equal(t, domain.MatchGroupConfirmed, live.Status)
	require.Equal(t, j2, live.BookItems[0].RefID)
	require.Equal(t, 1, f.events(t, reversed.MatchGroupID, "match-group.reversed"))

	other := f.line(t, "42.00")
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, other, j1, "matcher-1"), "the reversed match released j1")
}

// Maker-checker: the group records both principals; the database itself
// refuses a maker-checker group decided by its proposer.
func TestMatchGroup_MakerChecker(t *testing.T) {
	f := newMG(t)
	l, j := f.line(t, "15.00"), uuid.New().String()
	require.NoError(t, testStore.ProposeMatch(f.ctx, f.tenantID, l, j, "maker-1"))
	_, err := testStore.ConfirmMatch(f.ctx, f.tenantID, l, "maker-1")
	require.ErrorIs(t, err, domain.ErrMatchSelfConfirmation)

	id := f.groups(t, domain.MatchGroupFilter{StatementLineID: l})[0].MatchGroupID
	_, err = testPool.Exec(context.Background(), `UPDATE bank_match_groups SET status = 'CONFIRMED',
		decided_by_principal_id = 'maker-1', decided_at = now() WHERE match_group_id = $1`, id)
	require.ErrorContains(t, err, "bank_match_groups_maker_checker")

	_, err = testStore.ConfirmMatch(f.ctx, f.tenantID, l, "checker-1")
	require.NoError(t, err)
	g := f.groups(t, domain.MatchGroupFilter{StatementLineID: l})[0]
	require.Equal(t, domain.MatchGroupConfirmed, g.Status)
	require.Equal(t, domain.MatchMethodMakerChecker, g.Method)
	require.Equal(t, "maker-1", g.ProposedByPrincipalID)
	require.Equal(t, "checker-1", *g.DecidedByPrincipalID)
	require.Equal(t, 1, f.events(t, g.MatchGroupID, "match-group.confirmed"))
}

// Many-to-one: one group, every journal with its allocation; each journal is
// reserved; an unmatch releases them and the same journals can be proposed
// again (they couldn't before: the old allocation rows were left behind).
func TestMatchGroup_ManyToOne(t *testing.T) {
	f := newMG(t)
	l, j1, j2 := f.line(t, "1000.00"), uuid.New().String(), uuid.New().String()
	allocs := []domain.JournalAllocation{{JournalID: j1, NetAmount: exact.Must("400")}, {JournalID: j2, NetAmount: exact.Must("600")}}
	require.NoError(t, testStore.ProposeMultiMatch(f.ctx, f.tenantID, l, allocs, "maker-1"))
	_, err := testStore.ConfirmMatch(f.ctx, f.tenantID, l, "checker-1")
	require.NoError(t, err)
	g := f.groups(t, domain.MatchGroupFilter{StatementLineID: l})[0]
	require.Len(t, g.BookItems, 2)
	require.Equal(t, "1000", g.BookTotal.String())

	other := f.line(t, "600.00")
	require.ErrorIs(t, testStore.MatchStatementLine(f.ctx, f.tenantID, other, j2, "matcher-1"), domain.ErrCounterpartAlreadyMatched)

	require.NoError(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, l, "split was wrong", "reviewer-1"))
	require.NoError(t, testStore.ProposeMultiMatch(f.ctx, f.tenantID, l, allocs, "maker-2"), "re-proposing the same journals must work")
	require.Len(t, f.groups(t, domain.MatchGroupFilter{StatementLineID: l}), 2)
}

// Groups and their sides are evidence: never deleted, facts never edited,
// transitions only forward, released items never re-activated.
func TestMatchGroup_EvidenceIsImmutable(t *testing.T) {
	f := newMG(t)
	l, j := f.line(t, "9.99"), uuid.New().String()
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, l, j, "matcher-1"))
	require.NoError(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, l, "wrong", "reviewer-1"))
	id := f.groups(t, domain.MatchGroupFilter{StatementLineID: l})[0].MatchGroupID
	ctx := context.Background()
	for name, c := range map[string]struct{ sql, want string }{
		"edit a fact":           {`UPDATE bank_match_groups SET bank_total = 1 WHERE match_group_id = $1`, "immutable"},
		"move backwards":        {`UPDATE bank_match_groups SET status = 'CONFIRMED' WHERE match_group_id = $1`, "is not allowed"},
		"delete a group":        {`DELETE FROM bank_match_groups WHERE match_group_id = $1`, "never deleted"},
		"delete a book item":    {`DELETE FROM bank_match_group_book_items WHERE match_group_id = $1`, "never deleted"},
		"re-activate an item":   {`UPDATE bank_match_group_book_items SET active = true WHERE match_group_id = $1`, "never re-activated"},
		"edit an item's amount": {`UPDATE bank_match_group_bank_items SET amount = 1 WHERE match_group_id = $1`, "immutable"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := testPool.Exec(ctx, c.sql, id)
			require.ErrorContains(t, err, c.want)
		})
	}
}

// Another tenant sees nothing, and may match its own journal of the same id.
func TestMatchGroup_TenantIsolation(t *testing.T) {
	a, b := newMG(t), newMG(t)
	j := uuid.New().String()
	la, lb := a.line(t, "5.00"), b.line(t, "5.00")
	require.NoError(t, testStore.MatchStatementLine(a.ctx, a.tenantID, la, j, "matcher-1"))
	id := a.groups(t, domain.MatchGroupFilter{StatementLineID: la})[0].MatchGroupID

	_, err := testStore.GetMatchGroup(b.ctx, b.tenantID, id)
	require.ErrorIs(t, err, domain.ErrMatchGroupNotFound)
	require.Empty(t, b.groups(t, domain.MatchGroupFilter{JournalID: j}))
	require.NoError(t, testStore.MatchStatementLine(b.ctx, b.tenantID, lb, j, "matcher-1"))

	_, err = testStore.ListMatchGroups(a.ctx, a.tenantID, domain.MatchGroupFilter{StatementLineID: la, JournalID: j})
	require.ErrorIs(t, err, domain.ErrInvalidMatchGroupFilter)
}

// A line in a proposed state with no live group is inconsistent: confirming
// it is refused and changes nothing.
func TestMatchGroup_MissingGroupIsRefused(t *testing.T) {
	f := newMG(t)
	l := f.line(t, "3.00")
	_, err := testPool.Exec(context.Background(), `UPDATE statement_lines SET status = 'PENDING_CONFIRMATION',
		proposed_journal_id = $2, proposed_by_principal_id = 'maker-1', proposed_at = now() WHERE statement_line_id = $1`,
		l, uuid.New().String())
	require.NoError(t, err)
	_, err = testStore.ConfirmMatch(f.ctx, f.tenantID, l, "checker-1")
	require.ErrorIs(t, err, domain.ErrMatchGroupMissing)
	require.Equal(t, "PENDING_CONFIRMATION", f.lineStatus(t, l), "the refusal must roll the line back")
}

// Matches made before BR-03a are back-filled from the line columns, keeping
// their history; existing double claims are recorded and reported, never
// re-opened (report only), and no new match can join them.
func TestMatchGroup_BackfillAndLegacyIssues(t *testing.T) {
	f := newMG(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := testPool.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	j1, j2, j3, j4 := uuid.New().String(), uuid.New().String(), uuid.New().String(), uuid.New().String()
	txn := "txn-" + uuid.New().String()[:8]
	keeper, second, pending, multi, unmatched, bare := f.line(t, "50.00"), f.line(t, "50.00"), f.line(t, "60.00"),
		f.line(t, "1000.00"), f.line(t, "70.00"), f.line(t, "80.00")
	// Shapes the old code left behind (written directly, as it did).
	exec(`UPDATE statement_lines SET status = 'MATCHED', matched_journal_id = $2, matched_by_principal_id = 'm-1', matched_at = now() - interval '2 days' WHERE statement_line_id = $1`, keeper, j1)
	exec(`UPDATE statement_lines SET status = 'MATCHED', matched_journal_id = $2, matched_by_principal_id = 'm-2', matched_at = now() - interval '1 day' WHERE statement_line_id = $1`, second, j1)
	exec(`UPDATE statement_lines SET status = 'PENDING_CONFIRMATION', proposed_transaction_id = $2, proposed_by_principal_id = 'mk-1', proposed_at = now() WHERE statement_line_id = $1`, pending, txn)
	exec(`INSERT INTO statement_line_matched_journals (tenant_id, statement_line_id, journal_id, net_amount, net_amount_cents) VALUES ($1, $2, $3, 300, 30000), ($1, $2, $4, 700, 70000)`, f.tenantID, multi, j2, j3)
	exec(`UPDATE statement_lines SET status = 'MATCHED', matched_by_principal_id = 'm-3', matched_at = now() WHERE statement_line_id = $1`, multi)
	exec(`UPDATE statement_lines SET status = 'EXCEPTION', matched_journal_id = $2, matched_by_principal_id = 'm-4', matched_at = now() - interval '3 days', exception_reason = 'wrong payer', flagged_by_principal_id = 'rv-1', flagged_at = now() WHERE statement_line_id = $1`, unmatched, j4)
	exec(`UPDATE statement_lines SET status = 'MATCHED', matched_by_principal_id = 'm-5', matched_at = now() WHERE statement_line_id = $1`, bare)

	exec(`SELECT backfill_bank_match_groups()`)
	exec(`SELECT backfill_bank_match_groups()`) // idempotent
	one := func(line string) domain.MatchGroup {
		t.Helper()
		gs := f.groups(t, domain.MatchGroupFilter{StatementLineID: line})
		require.Len(t, gs, 1, "line %s", line)
		require.Equal(t, "legacy-backfill", gs[0].Source)
		require.Equal(t, domain.MatchMethodLegacy, gs[0].Method)
		return gs[0]
	}
	k, s := one(keeper), one(second)
	require.Equal(t, domain.MatchGroupConfirmed, k.Status)
	require.Nil(t, k.LegacyIssue, "the earliest confirmed match keeps the journal")
	require.Equal(t, "double_claim", *s.LegacyIssue)
	require.True(t, s.BookItems[0].LegacyDoubleClaim)
	require.Equal(t, domain.MatchGroupConfirmed, s.Status, "report only: never re-opened")
	p := one(pending)
	require.Equal(t, domain.MatchGroupProposed, p.Status)
	require.Equal(t, domain.MatchRefCanonicalTxn, p.BookItems[0].RefType)
	m := one(multi)
	require.Len(t, m.BookItems, 2)
	require.Equal(t, "1000", m.BookTotal.String())
	u := one(unmatched)
	require.Equal(t, domain.MatchGroupReversed, u.Status)
	require.Equal(t, "wrong payer", *u.ReversalReason)
	require.Equal(t, "rv-1", *u.ReversedByPrincipalID)
	b := one(bare)
	require.Equal(t, "no_counterpart_recorded", *b.LegacyIssue)
	require.Empty(t, b.BookItems)

	// Certification counts back-filled matches as before (their journals).
	var counted bool
	require.NoError(t, testPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bank_match_group_book_items
		WHERE ref_id = $1 AND active)`, j2).Scan(&counted))
	require.True(t, counted)

	// No new match can claim j1 while either live match holds it.
	fresh := f.line(t, "50.00")
	require.ErrorIs(t, testStore.MatchStatementLine(f.ctx, f.tenantID, fresh, j1, "matcher-1"), domain.ErrCounterpartAlreadyMatched)
	require.NoError(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, keeper, "review: the second payment is the real one", "reviewer-1"))
	require.ErrorIs(t, testStore.MatchStatementLine(f.ctx, f.tenantID, fresh, j1, "matcher-1"), domain.ErrCounterpartAlreadyMatched,
		"the flagged double claim still holds j1")
	require.NoError(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, second, "review: duplicate", "reviewer-1"))
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, fresh, j1, "matcher-1"))

	// The review report (read-only).
	sql, err := os.ReadFile("../../deployments/reports/br03a_match_group_legacy_issues.sql")
	require.NoError(t, err)
	hash := func() string {
		var h string
		require.NoError(t, testPool.QueryRow(ctx, `SELECT md5(string_agg(match_group_id::text || status, ',' ORDER BY match_group_id)) FROM bank_match_groups`).Scan(&h))
		return h
	}
	before := hash()
	rows, err := testPool.Query(ctx, string(sql))
	require.NoError(t, err)
	var issues []string
	for rows.Next() {
		vals, err := rows.Values()
		require.NoError(t, err)
		if vals[0] == f.tenantID {
			issues = append(issues, vals[1].(string)+"|"+vals[6].(string))
		}
	}
	rows.Close()
	// The double claim was resolved above (both reversed), so only the bare
	// match is left to review.
	require.Equal(t, []string{"no_counterpart_recorded|" + bare}, issues)
	require.Equal(t, before, hash(), "the report must not change anything")

	// Leave no CONFIRMED many-to-one match behind: TestMigration000015DownGuard
	// (a later file) needs none to exist when its "succeeds" half runs.
	require.NoError(t, testStore.UnmatchWithReason(f.ctx, f.tenantID, multi, "test cleanup", "reviewer-1"))
}

// The report lists every live match on a double-claimed counterpart.
func TestMatchGroup_ReportListsDoubleClaims(t *testing.T) {
	f := newMG(t)
	ctx := context.Background()
	j := uuid.New().String()
	a, b := f.line(t, "20.00"), f.line(t, "20.00")
	for i, l := range []string{a, b} {
		_, err := testPool.Exec(ctx, `UPDATE statement_lines SET status = 'MATCHED', matched_journal_id = $2,
			matched_by_principal_id = 'm', matched_at = now() + make_interval(secs => $3) WHERE statement_line_id = $1`, l, j, i)
		require.NoError(t, err)
	}
	_, err := testPool.Exec(ctx, `SELECT backfill_bank_match_groups()`)
	require.NoError(t, err)
	sql, err := os.ReadFile("../../deployments/reports/br03a_match_group_legacy_issues.sql")
	require.NoError(t, err)
	rows, err := testPool.Query(ctx, string(sql))
	require.NoError(t, err)
	var got []string
	for rows.Next() {
		vals, err := rows.Values()
		require.NoError(t, err)
		if vals[0] == f.tenantID {
			got = append(got, vals[1].(string)+"|"+vals[3].(string)+"|"+vals[6].(string))
		}
	}
	rows.Close()
	require.ElementsMatch(t, []string{"double_claim|" + j + "|" + a, "double_claim|" + j + "|" + b}, got)
}

func TestMatchGroup_DownMigrationRefusesWithLiveGroups(t *testing.T) {
	f := newMG(t)
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, f.line(t, "1.00"), uuid.New().String(), "matcher-1"))
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(context.Background(), readMigrationFile(t, "000024_bank_match_groups.down.sql"))
	_, _ = conn.Exec(context.Background(), "ROLLBACK")
	require.ErrorContains(t, err, "refusing to roll back 000024")
}

// A proposed (unconfirmed) match explains nothing at certification: its line
// and its journal's book item are both still unresolved. With a tolerance of
// one unresolved item the run is refused until a checker confirms it.
func TestMatchGroup_ProposedMatchIsNotCountedAtCertification(t *testing.T) {
	sc := newScenario(t, 1, "0", "1000000") // one unresolved item allowed; per cent 0 so the count governs
	receipt, payment := lineIn("EUR", "5000"), lineIn("EUR", "-1200")
	b := book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200"))
	_, _, err := testStore.FreezePopulation(context.Background(), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(),
		withGL(b, sc.date, "EUR", glOf("10000", b)), bnk03Bank("EUR", "10000", receipt, payment))
	require.NoError(t, err)
	require.NoError(t, testStore.ProposeMatch(sc.ctx, sc.tenantID, receipt.LineID, sc.j1, "maker-1"))
	require.NoError(t, testStore.MatchStatementLine(sc.ctx, sc.tenantID, payment.LineID, sc.j2, "matcher-1"))
	require.ErrorIs(t, sc.certify(), domain.ErrMaterialResidualBlocked, "the pending line and its journal are two unresolved items")

	_, err = testStore.ConfirmMatch(sc.ctx, sc.tenantID, receipt.LineID, "checker-1")
	require.NoError(t, err)
	require.NoError(t, sc.certify())
}

// The guarantee concurrent claims rely on, tested directly: with one live
// claim on a journal, the database itself refuses a second live claim (the
// service's own check can race; this index can't).
func TestMatchGroup_DatabaseRefusesASecondLiveClaim(t *testing.T) {
	f := newMG(t)
	j := uuid.New().String()
	require.NoError(t, testStore.MatchStatementLine(f.ctx, f.tenantID, f.line(t, "1.00"), j, "matcher-1"))
	other := f.line(t, "1.00")
	ctx := context.Background()
	var gid string
	require.NoError(t, testPool.QueryRow(ctx, `INSERT INTO bank_match_groups (tenant_id, legal_entity_id, bank_account_id, status,
		method, book_ref_type, currency, bank_total, book_total, difference, proposed_by_principal_id, proposed_at)
		VALUES ($1, $2, $3, 'PROPOSED', 'MAKER_CHECKER', 'JOURNAL', 'EUR', 1, 1, 0, 'maker-1', now()) RETURNING match_group_id::text`,
		f.tenantID, f.leID, f.acctID).Scan(&gid))
	_, err := testPool.Exec(ctx, `INSERT INTO bank_match_group_bank_items (match_group_id, tenant_id, statement_line_id, amount, active)
		VALUES ($1, $2, $3, 1, true)`, gid, f.tenantID, other)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, `INSERT INTO bank_match_group_book_items (match_group_id, tenant_id, ref_type, ref_id, amount, active)
		VALUES ($1, $2, 'JOURNAL', $3, 1, true)`, gid, f.tenantID, j)
	require.ErrorContains(t, err, "uq_bank_match_ref_active")
	// The same for a line: one live group per statement line.
	_, err = testPool.Exec(ctx, `INSERT INTO bank_match_group_bank_items (match_group_id, tenant_id, statement_line_id, amount, active)
		SELECT $1, $2, statement_line_id, amount, true FROM bank_match_group_bank_items WHERE match_group_id <> $1 AND tenant_id = $2 LIMIT 1`,
		gid, f.tenantID)
	require.ErrorContains(t, err, "uq_bank_match_line_active")
}
