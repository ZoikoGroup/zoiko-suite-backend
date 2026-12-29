//go:build integration

package store_test

// BR-04c: the frozen candidate window and the date-tolerance pass, against
// Postgres. The window is evidence stored beside (never inside) the as-of book
// population; the pass proposes, for a human, a posting 1..N calendar days
// BEFORE a bank line, exactly one for exactly one.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/tolerance"
)

const tolEngineRules = `{"schema":1,"passes":[` +
	`{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]},` +
	`{"id":"DATE1","kind":"DATE_TOLERANCE","action":"PROPOSE",` +
	`"tolerance":{"source":"financial-control-svc","metric":"BANK_RECON_DATE","context":"BANK_RECONCILIATION_MATCHING"}}],"ambiguity":"LEAVE_UNMATCHED"}`

// winItem is a FINALIZED posting of the window on the account the runs use.
func winItem(journal, amount, date string) domain.WindowItem {
	return domain.WindowItem{RecordID: uuid.NewString(), JournalID: journal, Reference: "GL-" + journal[:8], AccountCode: "1000",
		Amount: exact.Must(amount), Currency: "EUR", TransactionDate: date, PostedAt: "2026-11-28T10:00:00Z", JournalStatus: "FINALIZED"}
}

func (m *mfx) window(items ...domain.WindowItem) *domain.CandidateWindow {
	return &domain.CandidateWindow{CashAccountCode: "1000", DateFrom: "2026-11-27", DateTo: "2026-11-30",
		Watermark: "gl1:n=" + uuid.NewString()[:6], Source: "test", Items: items}
}

func (m *mfx) freezeWindow(items ...domain.WindowItem) *domain.CandidateWindowSummary {
	m.t.Helper()
	sum, created, err := m.st.FreezeCandidateWindow(m.ctx, m.tenant, m.sc.run.RunID, "freezer-1", newCorr(), m.window(items...))
	require.NoError(m.t, err)
	require.True(m.t, created)
	return sum
}

func (m *mfx) windowLines() int {
	return m.count(`SELECT COUNT(*) FROM reconciliation_candidate_window_lines WHERE tenant_id = $1`, m.tenant)
}

func newTolMFX(t *testing.T, lines []domain.BankLine, items []domain.BookItem) *mfx {
	return newMFX(t, tolEngineRules, lines, items)
}

func TestWindow_SpecComesFromThePinAndTheRun(t *testing.T) {
	m := newTolMFX(t, []domain.BankLine{engBank("A", "100")}, []domain.BookItem{engBook("A", "100")})
	spec, err := m.st.CandidateWindowSpec(m.ctx, m.tenant, m.sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, "2026-11-27", spec.DateFrom, "the statement date minus the pinned 3 days")
	require.Equal(t, "2026-11-30", spec.DateTo, "never after the statement date: future evidence is not imported")
	require.Equal(t, 3, spec.ToleranceDays)
	require.Equal(t, "1000", spec.CashAccountCode)
	require.Equal(t, "33333333-3333-3333-3333-333333333333", spec.PolicyID)
}

func TestWindow_NoToleranceMeansNoWindow(t *testing.T) {
	// A rule set with no tolerance pass pins no tolerance: nothing to freeze.
	m := newMFX(t, engineRunRules, []domain.BankLine{engBank("A", "100")}, []domain.BookItem{engBook("A", "100")})
	_, err := m.st.CandidateWindowSpec(m.ctx, m.tenant, m.sc.run.RunID)
	require.ErrorIs(t, err, domain.ErrCandidateWindowNotNeeded)
	_, _, err = m.st.FreezeCandidateWindow(m.ctx, m.tenant, m.sc.run.RunID, "freezer-1", newCorr(), m.window())
	require.ErrorIs(t, err, domain.ErrCandidateWindowNotNeeded)
}

func TestWindow_ZeroDayToleranceMeansNoWindow(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	res := &fakeResolver{fn: func(q tolerance.Query) (*domain.PinnedTolerance, error) {
		p := goodTolerance(q)
		p.DateToleranceDays = 0
		p.PolicyDigest = p.ComputeDigest()
		return p, nil
	}}
	x := &rfx{t: t, st: ruleStore(res), res: res, tenant: sc.tenantID, entity: sc.leID, ctx: sc.ctx}
	set, _ := x.approvedSet("zero-tol", tolEngineRules)
	_, _, err := x.bind(sc.run.RunID, set.RuleSetID)
	require.NoError(t, err)
	sc.bank = bnk03Bank("EUR", "10000", lineIn("EUR", "5"))
	b := withGL(book(), sc.date, "EUR", glOf("10000", book()))
	_, _, err = x.st.FreezePopulation(context.Background(), sc.tenantID, sc.run.RunID, "freezer-1", newCorr(), b, sc.bank)
	require.NoError(t, err)
	_, err = x.st.CandidateWindowSpec(x.ctx, x.tenant, sc.run.RunID)
	require.ErrorIs(t, err, domain.ErrCandidateWindowNotNeeded, "zero tolerance is the safe default: no window, no pass")
}

func TestWindow_FreezeStoresEvidenceOnceAndMarksAsOfPostings(t *testing.T) {
	asOf := engBook("A", "100")
	m := newTolMFX(t, []domain.BankLine{engBank("A", "100")}, []domain.BookItem{asOf})
	early := winItem(uuid.NewString(), "250", "2026-11-28")
	shared := winItem(asOf.JournalID, "100", "2026-11-30")
	shared.RecordID = asOf.RecordID // the same ledger line as the as-of population

	sum := m.freezeWindow(early, shared)
	require.Equal(t, 2, sum.LineCount)
	require.Equal(t, "350", sum.TotalAmount.String())
	require.Equal(t, 3, sum.ToleranceDays)
	require.Equal(t, 1, m.count(`SELECT COUNT(*) FROM reconciliation_candidate_window_lines WHERE tenant_id = $1 AND in_as_of`, m.tenant),
		"the shared posting is flagged as also in the as-of population")

	// The as-of population is untouched.
	require.Equal(t, 1, m.count(`SELECT COUNT(*) FROM reconciliation_book_population_lines WHERE tenant_id = $1`, m.tenant))

	// A repeat returns the stored window and writes nothing, whatever it carries.
	again, created, err := m.st.FreezeCandidateWindow(m.ctx, m.tenant, m.sc.run.RunID, "other-1", newCorr(), m.window(winItem(uuid.NewString(), "9", "2026-11-29")))
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, sum.WindowID, again.WindowID)
	require.Equal(t, sum.WindowHash, again.WindowHash)
	require.Equal(t, 2, m.windowLines())

	got, err := m.st.GetCandidateWindow(m.ctx, m.tenant, m.sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, sum.WindowHash, got.WindowHash)
}

func TestWindow_RefusesAnAnswerThatIsNotTheWindowAsked(t *testing.T) {
	m := newTolMFX(t, []domain.BankLine{engBank("A", "100")}, []domain.BookItem{engBook("A", "100")})
	run := func(w *domain.CandidateWindow) error {
		_, _, err := m.st.FreezeCandidateWindow(m.ctx, m.tenant, m.sc.run.RunID, "freezer-1", newCorr(), w)
		return err
	}
	j := uuid.NewString()
	wrongAccount := m.window(winItem(j, "1", "2026-11-29"))
	wrongAccount.CashAccountCode = "2000"
	wrongBounds := m.window(winItem(j, "1", "2026-11-29"))
	wrongBounds.DateFrom = "2026-11-20"
	future := m.window(winItem(j, "1", "2026-12-01"))
	tooOld := m.window(winItem(j, "1", "2026-11-26"))
	dupe := winItem(j, "1", "2026-11-29")
	duplicated := m.window(dupe, dupe)
	for name, w := range map[string]*domain.CandidateWindow{"account": wrongAccount, "bounds": wrongBounds,
		"a posting after the statement date": future, "a posting before the window": tooOld, "a record twice": duplicated} {
		require.ErrorIs(t, run(w), domain.ErrBookSourceInconsistent, name)
	}
	require.Equal(t, 0, m.windowLines(), "a refused answer leaves nothing behind")
	require.ErrorIs(t, func() error { _, err := m.st.GetCandidateWindow(m.ctx, m.tenant, m.sc.run.RunID); return err }(), domain.ErrCandidateWindowNotFrozen)
}

func TestWindow_IsAppendOnly(t *testing.T) {
	m := newTolMFX(t, []domain.BankLine{engBank("A", "100")}, []domain.BookItem{engBook("A", "100")})
	m.freezeWindow(winItem(uuid.NewString(), "5", "2026-11-29"))
	ctx := context.Background()
	for _, q := range []string{
		`UPDATE reconciliation_candidate_window_lines SET amount = 1 WHERE tenant_id = '` + m.tenant + `'`,
		`DELETE FROM reconciliation_candidate_window_lines WHERE tenant_id = '` + m.tenant + `'`,
		`UPDATE reconciliation_candidate_windows SET window_hash = 'x' WHERE tenant_id = '` + m.tenant + `'`,
		`DELETE FROM reconciliation_candidate_windows WHERE tenant_id = '` + m.tenant + `'`,
	} {
		_, err := testPool.Exec(ctx, q)
		require.Error(t, err, q)
		require.Contains(t, err.Error(), "append-only")
	}
}

func TestToleranceRun_ProposesAnEarlierPostingForAHuman(t *testing.T) {
	line := engBank("BANK-77", "250") // no matching reference anywhere: only the tolerance pass can help
	m := newTolMFX(t, []domain.BankLine{line}, []domain.BookItem{engBook("OTHER", "9")})
	j := uuid.NewString()
	m.freezeWindow(winItem(j, "250", "2026-11-28"))

	res, err := m.runEngine()
	require.NoError(t, err)
	require.Len(t, res.Matches, 1)
	got := res.Matches[0]
	require.Equal(t, "DATE1", got.PassID)
	require.Equal(t, domain.ConfidenceWithinTolerance, got.Confidence)
	require.Equal(t, "PROPOSED", got.Status, "a tolerance match is never confirmed by the engine")
	require.Equal(t, j, got.JournalID)
	require.Equal(t, "PENDING_CONFIRMATION", m.lineStatus(line.LineID))

	// A human who did not prepare it confirms it; the preparer cannot.
	_, err = m.st.ConfirmMatchGroup(m.ctx, m.tenant, got.MatchGroupID, "preparer-1")
	require.ErrorIs(t, err, domain.ErrMatchSelfConfirmation)
	confirmed, err := m.st.ConfirmMatchGroup(m.ctx, m.tenant, got.MatchGroupID, "checker-1")
	require.NoError(t, err)
	require.Equal(t, domain.MatchGroupConfirmed, confirmed.Status)
	require.Equal(t, "MATCHED", m.lineStatus(line.LineID))

	// The as-of population never changed, and a second run records nothing.
	require.Equal(t, 1, m.count(`SELECT COUNT(*) FROM reconciliation_book_population_lines WHERE tenant_id = $1`, m.tenant))
	again, err := m.runEngine()
	require.NoError(t, err)
	require.Empty(t, again.Matches)
}

func TestToleranceRun_WithoutAFrozenWindowThePassIsDormant(t *testing.T) {
	line := engBank("BANK-77", "250")
	m := newTolMFX(t, []domain.BankLine{line}, []domain.BookItem{engBook("OTHER", "9")})
	res, err := m.runEngine()
	require.NoError(t, err)
	require.Empty(t, res.Matches)
	require.Len(t, res.SkippedPasses, 1)
	require.Equal(t, "UNMATCHED", m.lineStatus(line.LineID))
}

func TestToleranceRun_WhatTheWindowMustNotOffer(t *testing.T) {
	line := engBank("BANK-77", "250")
	m := newTolMFX(t, []domain.BankLine{line}, []domain.BookItem{engBook("OTHER", "9")})
	reversed := winItem(uuid.NewString(), "250", "2026-11-28")
	reversed.JournalStatus = "REVERSED"
	reversing := winItem(uuid.NewString(), "-250", "2026-11-29")
	reversing.ReversalOf = reversed.JournalID
	tooEarly := winItem(uuid.NewString(), "250", "2026-11-27") // exactly 3 days: allowed, so excluded below by ambiguity test
	_ = tooEarly
	sameDay := winItem(uuid.NewString(), "250", "2026-11-30") // the exact passes' territory, not the window's
	m.freezeWindow(reversed, reversing, sameDay)
	res, err := m.runEngine()
	require.NoError(t, err)
	require.Empty(t, res.Matches, "a reversed journal, its reversal and a same-day posting are never offered")
	require.Equal(t, "UNMATCHED", m.lineStatus(line.LineID))
}

func TestToleranceRun_TwoCandidatesIsAnExceptionNotAPick(t *testing.T) {
	line := engBank("BANK-77", "250")
	m := newTolMFX(t, []domain.BankLine{line}, []domain.BookItem{engBook("OTHER", "9")})
	m.freezeWindow(winItem(uuid.NewString(), "250", "2026-11-29"), winItem(uuid.NewString(), "250", "2026-11-28"))
	res, err := m.runEngine()
	require.NoError(t, err)
	require.Empty(t, res.Matches)
	require.Len(t, res.Exceptions, 1)
	require.Equal(t, domain.EngineReasonAmbiguousMatch, res.Exceptions[0].Code)
	require.Equal(t, "EXCEPTION", m.lineStatus(line.LineID))
}

func TestToleranceRun_AJournalAlreadyHeldIsNotOffered(t *testing.T) {
	l1, l2 := engBank("ONE", "250"), engBank("TWO", "250")
	asOfJ := engBook("ONE", "250") // l1 matches this exactly (key)
	m := newTolMFX(t, []domain.BankLine{l1, l2}, []domain.BookItem{asOfJ})
	j := uuid.NewString()
	m.freezeWindow(winItem(j, "250", "2026-11-29"))
	// l2 is proposed against the window journal by hand-driven record; l1 is then free for the exact pass.
	_, _, err := m.st.RecordEngineMatch(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
		RuleVersionID: m.pin.RuleVersionID, RulesSHA256: m.pin.RulesSHA256, PassID: "DATE1", Confidence: domain.ConfidenceWithinTolerance,
		FromWindow: true, LineIDs: []string{l2.LineID}, Refs: []domain.MatchGroupRef{{RefType: domain.MatchRefJournal, RefID: j, Amount: exact.Must("250")}}})
	require.NoError(t, err)
	res, err := m.runEngine()
	require.NoError(t, err)
	// l1 matches asOfJ by key; nothing claims j a second time.
	require.Len(t, res.Matches, 1)
	require.Equal(t, "EXACT1", res.Matches[0].PassID)
	require.Equal(t, 2, m.groups())
}

func TestRecordEngineMatch_WindowPathIsStrict(t *testing.T) {
	line := engBank("BANK-77", "250")
	m := newTolMFX(t, []domain.BankLine{line}, []domain.BookItem{engBook("OTHER", "9")})
	near, far, tooLate := uuid.NewString(), uuid.NewString(), uuid.NewString()
	asOf := engBook("ASOF", "250")
	_ = asOf
	m.freezeWindow(winItem(near, "250", "2026-11-29"), winItem(far, "250", "2026-11-27"), winItem(tooLate, "250", "2026-11-30"))
	rec := func(pass, conf string, fromWindow bool, journal, amount string) error {
		_, _, err := m.st.RecordEngineMatch(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
			RuleVersionID: m.pin.RuleVersionID, RulesSHA256: m.pin.RulesSHA256, PassID: pass, Confidence: conf, FromWindow: fromWindow,
			LineIDs: []string{line.LineID}, Refs: []domain.MatchGroupRef{{RefType: domain.MatchRefJournal, RefID: journal, Amount: exact.Must(amount)}}})
		return err
	}
	// A tolerance pass without the window, and a window match by an exact pass, are refused.
	require.ErrorIs(t, rec("DATE1", domain.ConfidenceWithinTolerance, false, near, "250"), domain.ErrEngineMatchPassAction)
	require.ErrorIs(t, rec("EXACT1", domain.ConfidenceExactKey, true, near, "250"), domain.ErrEngineMatchPassAction)
	// A journal that is not in the window.
	require.ErrorIs(t, rec("DATE1", domain.ConfidenceWithinTolerance, true, uuid.NewString(), "250"), domain.ErrEngineMatchNotInPopulation)
	// Wrong amount; the same-day posting (the exact passes' territory).
	require.ErrorIs(t, rec("DATE1", domain.ConfidenceWithinTolerance, true, near, "249"), domain.ErrEngineMatchInvalid)
	require.ErrorIs(t, rec("DATE1", domain.ConfidenceWithinTolerance, true, tooLate, "250"), domain.ErrEngineMatchInvalid)
	require.Equal(t, 0, m.groups())
	// The edge of the tolerance (3 days) and a day inside it are accepted.
	require.NoError(t, rec("DATE1", domain.ConfidenceWithinTolerance, true, far, "250"))
}

func TestRecordEngineMatch_WindowJournalOfTheAsOfPopulationIsRefused(t *testing.T) {
	asOf := engBook("A", "250")
	m := newTolMFX(t, []domain.BankLine{engBank("ZZZ", "250")}, []domain.BookItem{asOf})
	// A ledger line that is both in the as-of population and in the window (dated an earlier day for the test).
	shared := winItem(asOf.JournalID, "250", "2026-11-29")
	shared.RecordID = asOf.RecordID
	m.freezeWindow(shared)
	line := m.mustLine()
	_, _, err := m.st.RecordEngineMatch(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
		RuleVersionID: m.pin.RuleVersionID, RulesSHA256: m.pin.RulesSHA256, PassID: "DATE1", Confidence: domain.ConfidenceWithinTolerance, FromWindow: true,
		LineIDs: []string{line}, Refs: []domain.MatchGroupRef{{RefType: domain.MatchRefJournal, RefID: asOf.JournalID, Amount: exact.Must("250")}}})
	require.ErrorIs(t, err, domain.ErrEngineMatchInvalid)
}

func (m *mfx) mustLine() string {
	var id string
	require.NoError(m.t, testPool.QueryRow(context.Background(),
		`SELECT statement_line_id::text FROM statement_lines WHERE tenant_id = $1 LIMIT 1`, m.tenant).Scan(&id))
	return id
}
