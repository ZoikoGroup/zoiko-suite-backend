//go:build integration

package store_test

// BR-04a: RecordEngineMatch and the identity of an automatic match. The
// engine that DECIDES a match is BR-04b; RecordEngineMatch only records one
// that was already determined, and refuses anything the run's pin and frozen
// population do not support. Certification stays attributable to a human who
// prepared none of it.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

const confirmAndProposeRules = `{"schema":1,"passes":[` +
	`{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]},` +
	`{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"}],"ambiguity":"LEAVE_UNMATCHED"}`

// efx: a run pinned to the rules, then frozen with two bank lines (+5,000 and
// -1,200) and their two journals, plus a spare 5,000 line and journal for
// contention tests.
type efx struct {
	*rfx
	sc               *scenario
	set              *domain.MatchingRuleSet
	version          *domain.MatchingRuleVersion
	receipt, payment domain.BankLine
	spare            domain.BankLine
	j1, j2, j3       string
	pin              *domain.RunMatchingPin
}

func newEFX(t *testing.T, rulesDoc string) *efx {
	return newEFXFrom(t, func(x *rfx) (*domain.MatchingRuleSet, *domain.MatchingRuleVersion) {
		return x.approvedSet("engine", rulesDoc)
	})
}

// newEFXFrom is newEFX with the rule set made by mk (a test may need one the
// service itself would no longer let it publish).
func newEFXFrom(t *testing.T, mk func(x *rfx) (*domain.MatchingRuleSet, *domain.MatchingRuleVersion)) *efx {
	sc := newScenario(t, 0, "0", "0")
	res := &fakeResolver{}
	x := &rfx{t: t, st: ruleStore(res), res: res, tenant: sc.tenantID, entity: sc.leID, ctx: sc.ctx}
	set, v := mk(x)
	pin, _, err := x.bind(sc.run.RunID, set.RuleSetID)
	require.NoError(t, err)

	e := &efx{rfx: x, sc: sc, set: set, version: v, pin: pin, j1: sc.j1, j2: sc.j2, j3: uuid.NewString()}
	e.receipt, e.payment, e.spare = lineIn("EUR", "5000"), lineIn("EUR", "-1200"), lineIn("EUR", "5000")
	sc.bank = bnk03Bank("EUR", "10000", e.receipt, e.payment, e.spare)
	b := book(bookItem(e.j1, "5000"), bookItem(e.j2, "-1200"), bookItem(e.j3, "5000"))
	b = withGL(b, sc.date, "EUR", glOf("10000", b))
	_, _, err = x.st.FreezePopulation(context.Background(), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), b, sc.bank)
	require.NoError(t, err)
	return e
}

func (e *efx) match(pass, confidence string, lines []string, refs ...domain.MatchGroupRef) domain.EngineMatch {
	return domain.EngineMatch{RuleVersionID: e.pin.RuleVersionID, RulesSHA256: e.pin.RulesSHA256, PassID: pass,
		Confidence: confidence, LineIDs: lines, Refs: refs}
}

func (e *efx) record(m domain.EngineMatch) (*domain.MatchGroup, bool, error) {
	return e.st.RecordEngineMatch(e.ctx, e.tenant, e.sc.run.RunID, "preparer-1", newCorr(), m)
}

func (e *efx) exactReceipt() domain.EngineMatch {
	return e.match("EXACT1", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(e.j1, "5000"))
}

func (e *efx) groups() int {
	return e.count(`SELECT COUNT(*) FROM bank_match_groups WHERE tenant_id = $1 AND run_id = $2`, e.tenant, e.sc.run.RunID)
}

func (e *efx) allGroups() int {
	return e.count(`SELECT COUNT(*) FROM bank_match_groups WHERE tenant_id = $1`, e.tenant)
}

func (e *efx) lineStatus(id string) string {
	l, err := e.st.GetStatementLine(e.ctx, id)
	require.NoError(e.t, err)
	return string(l.Status)
}

func (e *efx) createdEvents() int {
	return e.count(`SELECT COUNT(*) FROM eventing_outbox WHERE tenant_id = $1 AND event_type LIKE '%match-group.created'`, e.tenant)
}

// A match the rules confirm themselves: a group with all three identities
// recorded, no human checker, its lines MATCHED.
func TestEngine_RuleConfirmedMatchRecordsEveryIdentity(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g, created, err := e.record(e.exactReceipt())
	require.NoError(t, err)
	require.True(t, created)

	require.Equal(t, domain.MatchMethodAutomatic, g.Method)
	require.Equal(t, domain.MatchGroupConfirmed, g.Status)
	require.Equal(t, "preparer-1", g.ProposedByPrincipalID, "prepared_by: the human on whose behalf matching ran")
	require.Nil(t, g.DecidedByPrincipalID, "confirmed_by: none; the rule confirmed it")
	require.Equal(t, engineID, *g.ExecutedByPrincipalID, "executed_by: the engine's own configured identity")
	require.Equal(t, e.sc.run.RunID, *g.RunID)
	require.Equal(t, e.pin.RuleVersionID, *g.RuleVersionID)
	require.Equal(t, e.pin.RulesSHA256, *g.RulesSHA256)
	require.Equal(t, "EXACT1", *g.PassID)
	require.Equal(t, domain.ConfidenceExactKey, *g.Confidence)
	require.Equal(t, "5000", g.BankTotal.String())
	require.Equal(t, "0", g.Difference.String())
	require.Len(t, g.BankItems, 1)
	require.Equal(t, []domain.MatchGroupBookItem{{RefType: domain.MatchRefJournal, RefID: e.j1, Amount: exact.Must("5000"), Active: true}}, g.BookItems)

	l, err := e.st.GetStatementLine(e.ctx, e.receipt.LineID)
	require.NoError(t, err)
	require.Equal(t, domain.StatementLineStatusMatched, l.Status)
	require.Equal(t, engineID, *l.MatchedByPrincipalID)
	require.Equal(t, "preparer-1", *l.ProposedByPrincipalID)

	require.Equal(t, 1, e.events(g.MatchGroupID, "match-group.created"))
	require.Equal(t, 1, e.events(e.receipt.LineID, "matched"), "the per-line fact existing consumers read")
}

func TestEngine_ReplayCreatesNoDuplicateGroupOrEvent(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	first, created, err := e.record(e.exactReceipt())
	require.NoError(t, err)
	require.True(t, created)
	events := e.createdEvents()

	again, created, err := e.record(e.exactReceipt())
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.MatchGroupID, again.MatchGroupID)
	require.Equal(t, 1, e.groups())
	require.Equal(t, events, e.createdEvents())
	require.Equal(t, 1, e.events(e.receipt.LineID, "matched"))

	// The same line with other counterparts is not a replay: it is refused.
	_, _, err = e.record(e.match("EXACT1", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(e.j3, "5000")))
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	require.Equal(t, 1, e.groups())
}

func TestEngine_ProposeActionNeedsAHumanChecker(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g, _, err := e.record(e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID}, jref(e.j1, "5000")))
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupProposed, g.Status)
	require.Equal(t, domain.MatchMethodAutomatic, g.Method)
	require.Nil(t, g.DecidedByPrincipalID)
	require.Equal(t, "PENDING_CONFIRMATION", e.lineStatus(e.receipt.LineID))
	require.Equal(t, 0, e.events(e.receipt.LineID, "matched"), "a proposal is not a match yet")

	// The preparer, the engine and the configured engine identity cannot confirm.
	_, err = e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "preparer-1")
	require.ErrorIs(t, err, domain.ErrMatchSelfConfirmation)
	_, err = e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, engineID)
	require.ErrorIs(t, err, domain.ErrMatchSelfConfirmation)
	require.Equal(t, "PENDING_CONFIRMATION", e.lineStatus(e.receipt.LineID))

	confirmed, err := e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "checker-1")
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupConfirmed, confirmed.Status)
	require.Equal(t, "checker-1", *confirmed.DecidedByPrincipalID)
	require.Equal(t, "preparer-1", confirmed.ProposedByPrincipalID)
	require.Equal(t, engineID, *confirmed.ExecutedByPrincipalID, "the engine identity survives the human decision")
	require.Equal(t, "MATCHED", e.lineStatus(e.receipt.LineID))
}

func TestEngine_RejectedProposalReleasesEverything(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g, _, err := e.record(e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID}, jref(e.j1, "5000")))
	require.NoError(t, err)
	_, err = e.st.RejectMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "checker-1", "wrong customer")
	require.NoError(t, err)
	require.Equal(t, "EXCEPTION", e.lineStatus(e.receipt.LineID))
	// The journal is free again: the same pass may match it to another line.
	_, created, err := e.record(e.match("EXACT1", domain.ConfidenceExactKey, []string{e.spare.LineID}, jref(e.j1, "5000")))
	require.NoError(t, err)
	require.True(t, created)
}

func TestEngine_ReversalOfARuleConfirmedMatch(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g, _, err := e.record(e.exactReceipt())
	require.NoError(t, err)
	rev, err := e.st.ReverseMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "checker-1", "matched in error")
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupReversed, rev.Status)
	require.Nil(t, rev.DecidedByPrincipalID)
	require.Equal(t, "EXCEPTION", e.lineStatus(e.receipt.LineID))
}

func TestEngine_RefusalsLeaveNothingBehind(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	otherRun := mustRun(t, e.tenant, e.entity, newAcct(), "2026-12-01", "creator-1")
	stray := seedLineInCurrency(t, e.tenant, e.entity, e.sc.acctID, "2026-11-30", "EUR", exact.Must("5000")) // not in any frozen population

	cases := []struct {
		name string
		m    func() domain.EngineMatch
		want error
	}{
		{"unknown rule version", func() domain.EngineMatch {
			m := e.exactReceipt()
			m.RuleVersionID = uuid.NewString()
			return m
		}, domain.ErrEngineMatchRuleMismatch},
		{"digest differs from the pin", func() domain.EngineMatch {
			m := e.exactReceipt()
			m.RulesSHA256 = digestB
			return m
		}, domain.ErrEngineMatchRuleMismatch},
		{"unknown pass", func() domain.EngineMatch {
			m := e.exactReceipt()
			m.PassID = "NOSUCH"
			return m
		}, domain.ErrEngineMatchInvalid},
		{"confidence not of the pass", func() domain.EngineMatch {
			m := e.exactReceipt()
			m.Confidence = domain.ConfidenceExactAmountDate
			return m
		}, domain.ErrEngineMatchInvalid},
		{"no lines", func() domain.EngineMatch { m := e.exactReceipt(); m.LineIDs = nil; return m }, domain.ErrInvalidMatchGroupRequest},
		{"no counterparts", func() domain.EngineMatch { m := e.exactReceipt(); m.Refs = nil; return m }, domain.ErrInvalidMatchGroupRequest},
		{"a line twice", func() domain.EngineMatch {
			m := e.exactReceipt()
			m.LineIDs = []string{e.receipt.LineID, e.receipt.LineID}
			return m
		}, domain.ErrInvalidMatchGroupRequest},
		{"line outside the frozen population", func() domain.EngineMatch {
			m := e.exactReceipt()
			m.LineIDs = []string{stray.StatementLineID}
			return m
		}, domain.ErrEngineMatchNotInPopulation},
		{"unknown line", func() domain.EngineMatch {
			m := e.exactReceipt()
			m.LineIDs = []string{uuid.NewString()}
			return m
		}, domain.ErrStatementLineNotFound},
		{"journal outside the frozen book population", func() domain.EngineMatch {
			return e.match("EXACT1", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(uuid.NewString(), "5000"))
		}, domain.ErrEngineMatchNotInPopulation},
		{"a canonical transaction is not a book posting", func() domain.EngineMatch {
			return e.match("EXACT1", domain.ConfidenceExactKey, []string{e.receipt.LineID},
				domain.MatchGroupRef{RefType: domain.MatchRefCanonicalTxn, RefID: "txn-1", Amount: exact.Must("5000")})
		}, domain.ErrEngineMatchNotInPopulation},
		{"amount differs from the frozen posting", func() domain.EngineMatch {
			return e.match("EXACT1", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(e.j1, "4999.99"))
		}, domain.ErrEngineMatchInvalid},
		{"totals differ", func() domain.EngineMatch {
			return e.match("EXACT1", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(e.j2, "-1200"))
		}, domain.ErrMatchGroupTotalsDiffer},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := e.createdEvents()
			g, created, err := e.record(c.m())
			require.ErrorIs(t, err, c.want)
			require.Nil(t, g)
			require.False(t, created)
			require.Equal(t, 0, e.allGroups())
			require.Equal(t, before, e.createdEvents())
			require.Equal(t, "UNMATCHED", e.lineStatus(e.receipt.LineID))
		})
	}

	t.Run("a different run's population", func(t *testing.T) {
		_, _, err := e.st.RecordEngineMatch(e.ctx, e.tenant, otherRun.RunID, "preparer-1", newCorr(), e.exactReceipt())
		require.Error(t, err) // not pinned, not frozen: refused before anything is written
		require.Equal(t, 0, e.allGroups())
	})
}

func TestEngine_PreparerAndEngineIdentityRules(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	for name, preparer := range map[string]string{"blank": "", "whitespace": "  ", "the engine itself": engineID} {
		t.Run(name, func(t *testing.T) {
			_, _, err := e.st.RecordEngineMatch(e.ctx, e.tenant, e.sc.run.RunID, preparer, newCorr(), e.exactReceipt())
			require.ErrorIs(t, err, domain.ErrEngineMatchInvalid)
			require.Equal(t, 0, e.allGroups())
		})
	}
	t.Run("no engine identity configured", func(t *testing.T) {
		bare := store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"))
		_, _, err := bare.RecordEngineMatch(e.ctx, e.tenant, e.sc.run.RunID, "preparer-1", newCorr(), e.exactReceipt())
		require.ErrorIs(t, err, domain.ErrEngineIdentityNotConfigured)
		require.Equal(t, 0, e.allGroups())
	})
}

func TestEngine_RunStateRules(t *testing.T) {
	t.Run("run without a pin", func(t *testing.T) {
		sc := newScenario(t, 0, "0", "0")
		freezeLinesFor(t, sc)
		st := ruleStore(&fakeResolver{})
		_, _, err := st.RecordEngineMatch(sc.ctx, sc.tenantID, sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
			RuleVersionID: uuid.NewString(), RulesSHA256: digestA, PassID: "EXACT1", Confidence: domain.ConfidenceExactKey,
			LineIDs: []string{uuid.NewString()}, Refs: []domain.MatchGroupRef{jref(uuid.NewString(), "1")}})
		require.ErrorIs(t, err, domain.ErrRunMatchingRulesNotPinned)
	})
	t.Run("pinned but not frozen", func(t *testing.T) {
		sc := newScenario(t, 0, "0", "0")
		res := &fakeResolver{}
		x := &rfx{t: t, st: ruleStore(res), res: res, tenant: sc.tenantID, entity: sc.leID, ctx: sc.ctx}
		set, _ := x.approvedSet("engine", confirmAndProposeRules)
		pin, _, err := x.bind(sc.run.RunID, set.RuleSetID)
		require.NoError(t, err)
		_, _, err = x.st.RecordEngineMatch(sc.ctx, sc.tenantID, sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
			RuleVersionID: pin.RuleVersionID, RulesSHA256: pin.RulesSHA256, PassID: "EXACT1", Confidence: domain.ConfidenceExactKey,
			LineIDs: []string{uuid.NewString()}, Refs: []domain.MatchGroupRef{jref(uuid.NewString(), "1")}})
		require.ErrorIs(t, err, domain.ErrRunPopulationNotFrozen)
	})
	for _, status := range []string{"CERTIFIED", "SUPERSEDED", "FAILED"} {
		t.Run(status+" run", func(t *testing.T) {
			e := newEFX(t, confirmAndProposeRules)
			_, err := testPool.Exec(context.Background(), `UPDATE reconciliation_runs SET status = $2 WHERE run_id = $1`, e.sc.run.RunID, status)
			require.NoError(t, err)
			_, _, err = e.record(e.exactReceipt())
			require.ErrorIs(t, err, domain.ErrRunInvalidTransition)
			require.Equal(t, 0, e.allGroups())
		})
	}
}

// freezeLinesFor freezes sc's run with one line, so a "no pin" run is otherwise valid.
func freezeLinesFor(t *testing.T, sc *scenario) {
	t.Helper()
	freezeLines(t, sc.tenantID, sc.run, "EUR", "100")
}

// The tolerance pass is only a pinned reference in BR-04a: recording a match
// made by it needs the date check BR-04c adds, so it is refused here.
func TestEngine_TolerancePassIsNotRecordableYet(t *testing.T) {
	e := newEFX(t, tolRulesJSON)
	m := e.match("DATE1", domain.ConfidenceWithinTolerance, []string{e.receipt.LineID}, jref(e.j1, "5000"))
	_, _, err := e.record(m)
	require.ErrorIs(t, err, domain.ErrEngineMatchPassAction)
	require.Equal(t, 0, e.allGroups())
	// The exact pass of the same rule set still records.
	_, created, err := e.record(e.match("EXACT1", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(e.j1, "5000")))
	require.NoError(t, err)
	require.True(t, created)
}

func TestEngine_DuplicatesPassMakesNoMatch(t *testing.T) {
	e := newEFX(t, `{"schema":1,"passes":[{"id":"DUPS","kind":"DUPLICATES"},`+
		`{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]}],"ambiguity":"LEAVE_UNMATCHED"}`)
	m := e.match("DUPS", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(e.j1, "5000"))
	_, _, err := e.record(m)
	require.ErrorIs(t, err, domain.ErrEngineMatchPassAction)
}

func TestEngine_ExistingClaimsAreRespected(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	// A manual match already holds the journal.
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.payment.LineID, e.j1, "matcher-1"))
	_, _, err := e.record(e.exactReceipt())
	require.ErrorIs(t, err, domain.ErrCounterpartAlreadyMatched)
	require.Equal(t, "UNMATCHED", e.lineStatus(e.receipt.LineID))

	// A manual match already holds the line.
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.spare.LineID, e.j3, "matcher-1"))
	_, _, err = e.record(e.match("EXACT1", domain.ConfidenceExactKey, []string{e.spare.LineID}, jref(e.j3, "5000")))
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
}

func TestEngine_MultiLineGroupIsAtomic(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	// Two bank lines (5000 + 5000) against two journals (5000 + 5000), one of
	// the lines already taken: nothing at all is recorded.
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.spare.LineID, e.j3, "matcher-1"))
	_, _, err := e.record(e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID, e.spare.LineID},
		jref(e.j1, "5000"), jref(e.j3, "5000")))
	require.Error(t, err)
	require.Equal(t, 0, e.groups())
	require.Equal(t, "UNMATCHED", e.lineStatus(e.receipt.LineID), "the free line is untouched")

	// With both lines free it records as one group.
	e2 := newEFX(t, confirmAndProposeRules)
	g, created, err := e2.record(e2.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e2.receipt.LineID, e2.spare.LineID},
		jref(e2.j1, "5000"), jref(e2.j3, "5000")))
	require.NoError(t, err)
	require.True(t, created)
	require.Len(t, g.BankItems, 2)
	require.Len(t, g.BookItems, 2)
	require.Equal(t, "10000", g.BankTotal.String())
	require.Equal(t, "PENDING_CONFIRMATION", e2.lineStatus(e2.spare.LineID))
}

func TestEngine_ConcurrentIdenticalMatchesYieldOneGroupAndOneEvent(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	var wg sync.WaitGroup
	var created, replayed atomic.Int64
	ids := make(chan string, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, c, err := e.record(e.exactReceipt())
			if err != nil {
				t.Errorf("unexpected: %v", err)
				return
			}
			if c {
				created.Add(1)
			} else {
				replayed.Add(1)
			}
			ids <- g.MatchGroupID
		}()
	}
	wg.Wait()
	close(ids)
	require.Equal(t, int64(1), created.Load())
	require.Equal(t, int64(11), replayed.Load())
	first := ""
	for id := range ids {
		if first == "" {
			first = id
		}
		require.Equal(t, first, id)
	}
	require.Equal(t, 1, e.groups())
	require.Equal(t, 1, e.createdEvents())
	require.Equal(t, 1, e.events(e.receipt.LineID, "matched"))
}

func TestEngine_ConcurrentCompetingClaimsYieldOneWinner(t *testing.T) {
	// One line, two journals of the same amount.
	e := newEFX(t, confirmAndProposeRules)
	var wg sync.WaitGroup
	var won, lost atomic.Int64
	for _, j := range []string{e.j1, e.j3, e.j1, e.j3} {
		wg.Add(1)
		go func(j string) {
			defer wg.Done()
			_, c, err := e.record(e.match("EXACT1", domain.ConfidenceExactKey, []string{e.receipt.LineID}, jref(j, "5000")))
			switch {
			case err == nil && c:
				won.Add(1)
			case err == nil:
				// a replay of the winning match
			case errors.Is(err, domain.ErrInvalidTransition) || errors.Is(err, domain.ErrCounterpartAlreadyMatched):
				lost.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(j)
	}
	wg.Wait()
	require.Equal(t, int64(1), won.Load())
	require.Equal(t, 1, e.groups())

	// One journal, two lines of the same amount.
	e2 := newEFX(t, confirmAndProposeRules)
	var won2 atomic.Int64
	for _, l := range []string{e2.receipt.LineID, e2.spare.LineID, e2.receipt.LineID, e2.spare.LineID} {
		wg.Add(1)
		go func(l string) {
			defer wg.Done()
			_, c, err := e2.record(e2.match("EXACT1", domain.ConfidenceExactKey, []string{l}, jref(e2.j1, "5000")))
			if err == nil && c {
				won2.Add(1)
			} else if err != nil && !errors.Is(err, domain.ErrCounterpartAlreadyMatched) && !errors.Is(err, domain.ErrInvalidTransition) {
				t.Errorf("unexpected: %v", err)
			}
		}(l)
	}
	wg.Wait()
	require.Equal(t, int64(1), won2.Load())
	require.Equal(t, 1, e2.groups())
}

// A manual path has no way to produce an automatic group or carry engine
// provenance: those columns stay null.
func TestEngine_ManualMatchesCarryNoAutomaticIdentity(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g, err := e.st.ProposeMatchGroup(e.ctx, e.tenant, []string{e.receipt.LineID, e.spare.LineID},
		[]domain.MatchGroupRef{jref(e.j1, "5000"), jref(e.j3, "5000")}, "maker-1")
	require.NoError(t, err)
	require.Equal(t, domain.MatchMethodMakerChecker, g.Method)
	require.Nil(t, g.ExecutedByPrincipalID)
	require.Nil(t, g.RunID)
	require.Nil(t, g.RuleVersionID)
	require.Nil(t, g.PassID)

	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.payment.LineID, e.j2, "matcher-1"))
	gs, err := e.st.ListMatchGroups(e.ctx, e.tenant, domain.MatchGroupFilter{StatementLineID: e.payment.LineID})
	require.NoError(t, err)
	require.Len(t, gs, 1)
	require.Equal(t, domain.MatchMethodDirect, gs[0].Method)
	require.Nil(t, gs[0].ExecutedByPrincipalID)
}

// ── certification: attributable to a human who prepared none of it ───────────

// matchAll records all three lines' matches under the pin: the receipt and the
// spare by a CONFIRM pass, the payment by a PROPOSE pass a checker confirms.
func (e *efx) matchAll(checker string) {
	e.t.Helper()
	_, _, err := e.record(e.exactReceipt())
	require.NoError(e.t, err)
	_, _, err = e.record(e.match("EXACT1", domain.ConfidenceExactKey, []string{e.spare.LineID}, jref(e.j3, "5000")))
	require.NoError(e.t, err)
	g, _, err := e.record(e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e.payment.LineID}, jref(e.j2, "-1200")))
	require.NoError(e.t, err)
	_, err = e.st.ConfirmMatchGroup(e.ctx, e.tenant, g.MatchGroupID, checker)
	require.NoError(e.t, err)
}

func (e *efx) certifyAs(st *store.PgStore, who string) error {
	_, _, err := st.CertifyRun(context.Background(), e.tenant, e.sc.run.RunID, who, newCorr())
	return err
}

func TestEngine_CertificationExcludesEveryIdentityOfAnAutomaticMatch(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	e.matchAll("checker-1")

	for who, why := range map[string]string{
		"preparer-1": "the human who prepared the automatic matches",
		"checker-1":  "the human checker of an automatic proposal",
		"creator-1":  "the run creator",
		"freezer-1":  "the principal who froze the population",
		engineID:     "the engine's service identity (executed_by)",
	} {
		require.ErrorIs(t, e.certifyAs(e.st, who), domain.ErrRunSelfCertificationForbidden, why)
	}
	require.NoError(t, e.certifyAs(e.st, "certifier-1"), "an independent certifier can certify")
}

// The engine identity is excluded even when it is not configured the way it
// was when the match was made (a rotated identity is still on the record).
func TestEngine_CertificationExcludesAHistoricalEngineIdentity(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	e.matchAll("checker-1")
	rotated := store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithEngineIdentity("engine-v2"))
	require.ErrorIs(t, e.certifyAs(rotated, engineID), domain.ErrRunSelfCertificationForbidden, "the recorded executed_by")
	require.ErrorIs(t, e.certifyAs(rotated, "engine-v2"), domain.ErrRunSelfCertificationForbidden, "the configured identity")
	require.NoError(t, e.certifyAs(rotated, "certifier-1"))
}

// The configured engine identity can never certify, even on a run it made no match in.
func TestEngine_EngineIdentityCannotCertifyAnyRun(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	st := ruleStore(&fakeResolver{})
	_, _, err := st.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, engineID, newCorr())
	require.ErrorIs(t, err, domain.ErrRunSelfCertificationForbidden)
	_, _, err = st.CertifyRun(context.Background(), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
}

// An automatic proposal that was rejected still made its preparer, executor and
// checker part of the run's preparation: the group is the only record of them
// (a rejection clears the line projection), and certification must read it.
func TestEngine_CertificationExcludesIdentitiesOfARejectedAutomaticProposal(t *testing.T) {
	e := newEFX(t, confirmAndProposeRules)
	g, _, err := e.st.RecordEngineMatch(e.ctx, e.tenant, e.sc.run.RunID, "preparer-2", newCorr(),
		e.match("AMTDATE", domain.ConfidenceExactAmountDate, []string{e.receipt.LineID}, jref(e.j1, "5000")))
	require.NoError(t, err)
	_, err = e.st.RejectMatchGroup(e.ctx, e.tenant, g.MatchGroupID, "rejector-1", "wrong customer")
	require.NoError(t, err)
	// Everything is then matched by hand.
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.receipt.LineID, e.j1, "matcher-1"))
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.payment.LineID, e.j2, "matcher-1"))
	require.NoError(t, e.st.MatchStatementLine(e.ctx, e.tenant, e.spare.LineID, e.j3, "matcher-1"))

	rotated := store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithEngineIdentity("engine-v2"))
	require.ErrorIs(t, e.certifyAs(rotated, "preparer-2"), domain.ErrRunSelfCertificationForbidden, "the preparer of a rejected proposal")
	require.ErrorIs(t, e.certifyAs(rotated, "rejector-1"), domain.ErrRunSelfCertificationForbidden, "the checker who rejected it")
	require.ErrorIs(t, e.certifyAs(rotated, engineID), domain.ErrRunSelfCertificationForbidden, "the engine that executed it")
	require.NoError(t, e.certifyAs(rotated, "certifier-1"))
}
