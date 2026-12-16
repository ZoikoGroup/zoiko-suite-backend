//go:build integration

package store_test

// BR-04b: the matching engine's exact passes over a frozen run, end to end
// against Postgres: unique matches recorded through the BR-04a path under the
// run's pin; ambiguity and duplicates set aside, never picked; one
// transaction; idempotent; nothing claimed twice.

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

type mfx struct {
	*rfx
	sc  *scenario
	pin *domain.RunMatchingPin
}

func engBank(ref, amount string) domain.BankLine {
	l := lineIn("EUR", amount)
	l.Reference = ref
	return l
}

func engBook(ref, amount string) domain.BookItem {
	it := bookItem(uuid.NewString(), amount)
	it.Reference = ref
	return it
}

// newMFX freezes a pinned run over the given bank lines and journals.
func newMFX(t *testing.T, rulesDoc string, lines []domain.BankLine, items []domain.BookItem) *mfx {
	sc := newScenario(t, 0, "0", "0")
	res := &fakeResolver{}
	x := &rfx{t: t, st: ruleStore(res), res: res, tenant: sc.tenantID, entity: sc.leID, ctx: sc.ctx}
	set, _ := x.approvedSet("engine-run", rulesDoc)
	pin, _, err := x.bind(sc.run.RunID, set.RuleSetID)
	require.NoError(t, err)
	sc.bank = bnk03Bank("EUR", "10000", lines...)
	b := withGL(book(items...), sc.date, "EUR", glOf("10000", book(items...)))
	_, _, err = x.st.FreezePopulation(context.Background(), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), b, sc.bank)
	require.NoError(t, err)
	return &mfx{rfx: x, sc: sc, pin: pin}
}

func (m *mfx) runEngine() (*domain.EngineRunResult, error) {
	return m.st.RunMatchingEngine(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr())
}

func (m *mfx) groups() int {
	return m.count(`SELECT COUNT(*) FROM bank_match_groups WHERE tenant_id = $1 AND run_id = $2`, m.tenant, m.sc.run.RunID)
}

func (m *mfx) lineStatus(id string) string {
	l, err := m.st.GetStatementLine(m.ctx, id)
	require.NoError(m.t, err)
	return string(l.Status)
}

func (m *mfx) allEvents() int {
	return m.count(`SELECT COUNT(*) FROM eventing_outbox WHERE tenant_id = $1`, m.tenant)
}

const engineRunRules = `{"schema":1,"passes":[` +
	`{"id":"DUP","kind":"DUPLICATES"},` +
	`{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]},` +
	`{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"}],"ambiguity":"LEAVE_UNMATCHED"}`

type richScenario struct {
	*mfx
	a, b, c1, c2, d, e       domain.BankLine
	jA, jB1, jB2, jC, jD, jF domain.BookItem
}

func newRich(t *testing.T) *richScenario {
	r := &richScenario{
		a: engBank("INV-A", "100"), b: engBank("INV-B", "200"),
		c1: engBank("DUP-C", "50"), c2: engBank("DUP-C", "50"),
		d: engBank("BANKREF-D", "300"), e: engBank("LONE", "400"),
		jA: engBook("INV-A", "100"), jB1: engBook("INV-B", "200"), jB2: engBook("INV-B", "200"),
		jC: engBook("DUP-C", "50"), jD: engBook("GL-D", "300"), jF: engBook("OLD", "999"),
	}
	r.mfx = newMFX(t, engineRunRules,
		[]domain.BankLine{r.a, r.b, r.c1, r.c2, r.d, r.e},
		[]domain.BookItem{r.jA, r.jB1, r.jB2, r.jC, r.jD, r.jF})
	return r
}

func TestEngineRun_ExactPassesEndToEnd(t *testing.T) {
	r := newRich(t)
	res, err := r.runEngine()
	require.NoError(t, err)

	// Two matches: the key rule confirms, amount-and-date only proposes.
	require.Len(t, res.Matches, 2)
	byLine := map[string]domain.EngineRunMatch{}
	for _, m := range res.Matches {
		byLine[m.LineID] = m
	}
	require.Equal(t, "CONFIRMED", byLine[r.a.LineID].Status)
	require.Equal(t, "EXACT1", byLine[r.a.LineID].PassID)
	require.Equal(t, domain.ConfidenceExactKey, byLine[r.a.LineID].Confidence)
	require.Equal(t, "PROPOSED", byLine[r.d.LineID].Status)
	require.Equal(t, domain.ConfidenceExactAmountDate, byLine[r.d.LineID].Confidence)

	require.Equal(t, "MATCHED", r.lineStatus(r.a.LineID))
	require.Equal(t, "PENDING_CONFIRMATION", r.lineStatus(r.d.LineID))

	// Set aside for a human: the ambiguous line and both duplicates, with reasons.
	require.Equal(t, "EXCEPTION", r.lineStatus(r.b.LineID))
	require.Equal(t, "EXCEPTION", r.lineStatus(r.c1.LineID))
	require.Equal(t, "EXCEPTION", r.lineStatus(r.c2.LineID))
	codes := map[string]string{}
	for _, e := range res.Exceptions {
		codes[e.LineID] = e.Code
	}
	require.Equal(t, map[string]string{r.b.LineID: domain.EngineReasonAmbiguousMatch,
		r.c1.LineID: domain.EngineReasonDuplicateBankLines, r.c2.LineID: domain.EngineReasonDuplicateBankLines}, codes)
	require.Equal(t, 1, r.events(r.b.LineID, "exception.raised"))

	// A line with no candidate is simply outstanding.
	require.Equal(t, "UNMATCHED", r.lineStatus(r.e.LineID))

	// The identities of an automatic match; the rule-confirmed one has no checker.
	g, err := r.st.GetMatchGroup(r.ctx, r.tenant, byLine[r.a.LineID].MatchGroupID)
	require.NoError(t, err)
	require.Equal(t, domain.MatchMethodAutomatic, g.Method)
	require.Equal(t, "preparer-1", g.ProposedByPrincipalID)
	require.Equal(t, engineID, *g.ExecutedByPrincipalID)
	require.Nil(t, g.DecidedByPrincipalID)
	require.Equal(t, r.pin.RuleVersionID, *g.RuleVersionID)
	require.Equal(t, 2, r.groups())

	// The engine's own proposal still needs a human checker who is not the preparer.
	_, err = r.st.ConfirmMatchGroup(r.ctx, r.tenant, byLine[r.d.LineID].MatchGroupID, "preparer-1")
	require.ErrorIs(t, err, domain.ErrMatchSelfConfirmation)
	_, err = r.st.ConfirmMatchGroup(r.ctx, r.tenant, byLine[r.d.LineID].MatchGroupID, "checker-1")
	require.NoError(t, err)

	// The doubly-posted journals are reported, the unmatched journal is not a match.
	require.Equal(t, 6, res.EligibleBankLines)
	require.Equal(t, 6, res.EligibleBookJournals)
}

func TestEngineRun_SecondRunRecordsNothing(t *testing.T) {
	r := newRich(t)
	_, err := r.runEngine()
	require.NoError(t, err)
	groups, events := r.groups(), r.allEvents()

	again, err := r.runEngine()
	require.NoError(t, err)
	require.Empty(t, again.Matches)
	require.Empty(t, again.Exceptions)
	require.Equal(t, groups, r.groups())
	require.Equal(t, events, r.allEvents(), "a repeat run writes no event either")
}

// One transaction: if recording the second match fails, the first is not kept
// and no exception is flagged.
func TestEngineRun_IsAtomic(t *testing.T) {
	a, b := engBank("REF-1", "10"), engBank("REF-2", "20")
	dup1, dup2 := engBank("D", "5"), engBank("D", "5")
	m := newMFX(t, engineRunRules, []domain.BankLine{a, b, dup1, dup2},
		[]domain.BookItem{engBook("REF-1", "10"), engBook("REF-2", "20")})
	ctx := context.Background()
	_, err := testPool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION zz_fail_second_group() RETURNS trigger AS $$
		BEGIN
		  IF (SELECT COUNT(*) FROM bank_match_groups WHERE tenant_id = NEW.tenant_id) >= 1 THEN
		    RAISE EXCEPTION 'injected failure on the second group';
		  END IF;
		  RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER zz_fail_second_group BEFORE INSERT ON bank_match_groups
		  FOR EACH ROW EXECUTE FUNCTION zz_fail_second_group();`)
	require.NoError(t, err)
	_, runErr := m.runEngine()
	_, err = testPool.Exec(ctx, `DROP TRIGGER zz_fail_second_group ON bank_match_groups; DROP FUNCTION zz_fail_second_group();`)
	require.NoError(t, err)

	require.Error(t, runErr)
	require.Equal(t, 0, m.groups(), "the first match was rolled back with the second")
	for _, l := range []domain.BankLine{a, b, dup1, dup2} {
		require.Equal(t, "UNMATCHED", m.lineStatus(l.LineID), "no line changed, no exception flagged")
	}
	require.Equal(t, 0, m.events(dup1.LineID, "exception.raised"))

	// And once the fault is gone, the same call succeeds completely.
	res, err := m.runEngine()
	require.NoError(t, err)
	require.Len(t, res.Matches, 2)
	require.Len(t, res.Exceptions, 2)
}

// Two engines racing on one run record each match exactly once.
func TestEngineRun_ConcurrentRunsDoNotDoubleRecord(t *testing.T) {
	a := engBank("REF-1", "10")
	m := newMFX(t, engineRunRules, []domain.BankLine{a}, []domain.BookItem{engBook("REF-1", "10")})
	var wg sync.WaitGroup
	results := make([]*domain.EngineRunResult, 2)
	errs := make([]error, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = m.runEngine()
		}(i)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, 1, len(results[0].Matches)+len(results[1].Matches), "exactly one of them recorded it")
	require.Equal(t, 1, m.groups())
	require.Equal(t, "MATCHED", m.lineStatus(a.LineID))
}

// A journal already held by a live group is not offered again: no double claim.
func TestEngineRun_ClaimedJournalIsNotOffered(t *testing.T) {
	l1, l2 := engBank("X", "100"), engBank("Y", "100")
	j := engBook("X", "100")
	m := newMFX(t, engineRunRules, []domain.BankLine{l1, l2}, []domain.BookItem{j})
	// A proposal of l2 against j already stands (by amount and date).
	_, _, err := m.st.RecordEngineMatch(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
		RuleVersionID: m.pin.RuleVersionID, RulesSHA256: m.pin.RulesSHA256, PassID: "AMTDATE", Confidence: domain.ConfidenceExactAmountDate,
		LineIDs: []string{l2.LineID}, Refs: []domain.MatchGroupRef{{RefType: domain.MatchRefJournal, RefID: j.JournalID, Amount: exact.Must("100")}}})
	require.NoError(t, err)

	res, err := m.runEngine()
	require.NoError(t, err)
	require.Empty(t, res.Matches, "j is held; l1 must not claim it too")
	require.Empty(t, res.Exceptions)
	require.Equal(t, "UNMATCHED", m.lineStatus(l1.LineID))
	require.Equal(t, 1, m.groups())
}

func TestEngineRun_RefusesWhatItCannotRunSafely(t *testing.T) {
	l := engBank("X", "100")
	m := newMFX(t, engineRunRules, []domain.BankLine{l}, []domain.BookItem{engBook("X", "100")})

	// The engine identity can never be the preparer.
	_, err := m.st.RunMatchingEngine(m.ctx, m.tenant, m.sc.run.RunID, engineID, newCorr())
	require.ErrorIs(t, err, domain.ErrEngineMatchInvalid)
	_, err = m.st.RunMatchingEngine(m.ctx, m.tenant, m.sc.run.RunID, " ", newCorr())
	require.ErrorIs(t, err, domain.ErrEngineMatchInvalid)

	// No configured engine identity: fails closed.
	noIdentity := store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"))
	_, err = noIdentity.RunMatchingEngine(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr())
	require.ErrorIs(t, err, domain.ErrEngineIdentityNotConfigured)

	// Unknown run.
	_, err = m.st.RunMatchingEngine(m.ctx, m.tenant, uuid.NewString(), "preparer-1", newCorr())
	require.ErrorIs(t, err, domain.ErrRunNotFound)

	// A run not pinned to rules (the legacy path owns it).
	sc := newScenario(t, 0, "0", "0")
	b := withGL(book(), sc.date, "EUR", glOf("10000", book()))
	sc.bank = bnk03Bank("EUR", "10000", lineIn("EUR", "5"))
	_, _, err = testStore.FreezePopulation(context.Background(), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), b, sc.bank)
	require.NoError(t, err)
	_, err = ruleStore(&fakeResolver{}).RunMatchingEngine(sc.ctx, sc.tenantID, sc.run.RunID, "preparer-1", newCorr())
	require.ErrorIs(t, err, domain.ErrRunMatchingRulesNotPinned)

	// Pinned but not frozen.
	x := newRFX(t)
	run := x.run()
	set, _ := x.approvedSet("engine-unfrozen", engineRunRules)
	_, _, err = x.bind(run.RunID, set.RuleSetID)
	require.NoError(t, err)
	_, err = x.st.RunMatchingEngine(x.ctx, x.tenant, run.RunID, "preparer-1", newCorr())
	require.ErrorIs(t, err, domain.ErrRunPopulationNotFrozen)

	// Another tenant cannot see the run at all.
	_, err = m.st.RunMatchingEngine(m.ctx, newTenant(), m.sc.run.RunID, "preparer-1", newCorr())
	require.ErrorIs(t, err, domain.ErrRunNotFound)
}

// Amounts are exact: 100.00 and 100 are the same amount; 100.01 is not.
func TestEngineRun_ExactMoneyAndCurrency(t *testing.T) {
	same, near := engBank("R1", "100.00"), engBank("R2", "100.01")
	m := newMFX(t, engineRunRules, []domain.BankLine{same, near},
		[]domain.BookItem{engBook("R1", "100"), engBook("R2", "100")})
	res, err := m.runEngine()
	require.NoError(t, err)
	require.Len(t, res.Matches, 1)
	require.Equal(t, same.LineID, res.Matches[0].LineID)
	require.Equal(t, "UNMATCHED", m.lineStatus(near.LineID))
}

// A line a human (or an earlier run) flagged as an exception is not the
// engine's to re-match, even when a unique candidate now exists.
func TestEngineRun_ExceptionLinesAreLeftToHumans(t *testing.T) {
	l := engBank("X", "100")
	m := newMFX(t, engineRunRules, []domain.BankLine{l}, []domain.BookItem{engBook("X", "100")})
	require.NoError(t, m.st.FlagException(m.ctx, m.tenant, l.LineID, "customer queried this payment", "analyst-1"))

	res, err := m.runEngine()
	require.NoError(t, err)
	require.Empty(t, res.Matches)
	require.Equal(t, "EXCEPTION", m.lineStatus(l.LineID))
	require.Equal(t, 0, m.groups())
}
