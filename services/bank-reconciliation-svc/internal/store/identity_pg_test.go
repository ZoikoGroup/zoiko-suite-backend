//go:build integration

package store_test

// BR-04e: the frozen identity snapshot and the STABLE_IDENTITY pass, against Postgres. Identity is a verified chain, bank
// reference -> settled payment alias -> ledger origin, frozen as copied evidence; the pass matches only a unique chain
// whose amount, currency and date agree, and records the exact link it relied on.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

const identityRules = `{"schema":1,"passes":[` +
	`{"id":"IDENT","kind":"STABLE_IDENTITY","action":"CONFIRM"},` +
	`{"id":"AMTDATE","kind":"EXACT_AMOUNT_DATE","action":"PROPOSE"}],"ambiguity":"LEAVE_UNMATCHED"}`

func newIdentityMFX(t *testing.T, lines []domain.BankLine, items []domain.BookItem) *mfx {
	return newMFX(t, identityRules, lines, items)
}

// pair says: this bank line's reference is carried by payment `payment` of instruction `source`, and this journal's recorded
// origin is that instruction.
type idPair struct {
	line    domain.BankLine
	journal domain.BookItem
	payment string
	source  string
}

// freezeFor builds the freeze a healthy GL + payment-status would give for the pairs.
func (m *mfx) freezeFor(items []domain.BookItem, pairs ...idPair) domain.IdentityFreeze {
	m.t.Helper()
	origin := map[string]string{}
	var in domain.IdentityFreeze
	for _, p := range pairs {
		origin[p.journal.JournalID] = p.source
		in.Aliases = append(in.Aliases, domain.IdentityAlias{LineID: p.line.LineID, Reference: p.line.Reference, PaymentID: p.payment,
			SourceReference: p.source, EvidenceID: "ev-" + p.payment, EvidenceHash: "hash-" + p.payment, MappingVersion: "map1"})
	}
	for _, it := range items {
		o := domain.IdentityOriginInput{RecordID: it.RecordID, JournalID: it.JournalID, Amount: it.Amount, Currency: it.Currency}
		if s, ok := origin[it.JournalID]; ok {
			o.System, o.ObjectType, o.ObjectID = "payment-run-svc", "PAYMENT_INSTRUCTION", s
		}
		in.Origins = append(in.Origins, o)
	}
	in.OriginSource, in.AliasSource, in.ReferencesChecked = "gl/test", "payment-status/test", len(pairs)
	return in
}

func (m *mfx) freezeIdentity(in domain.IdentityFreeze) *domain.IdentitySnapshotSummary {
	m.t.Helper()
	sum, created, err := m.st.FreezeIdentitySnapshot(m.ctx, m.tenant, m.sc.run.RunID, "freezer-1", in)
	require.NoError(m.t, err)
	require.True(m.t, created)
	return sum
}

func TestIdentity_SpecNeedsAnIdentityPassAndListsTheReferences(t *testing.T) {
	l1, l2 := engBank("BANK-A", "100"), engBank("BANK-B", "50")
	l3 := engBank("BANK-A", "70") // the same reference on a second line
	m := newIdentityMFX(t, []domain.BankLine{l1, l2, l3}, []domain.BookItem{engBook("X", "100")})
	spec, err := m.st.IdentitySpec(m.ctx, m.tenant, m.sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, "1000", spec.CashAccountCode)
	require.Equal(t, "2026-11-30", spec.StatementDate)
	require.Len(t, spec.References, 2, "distinct references")
	byRef := map[string]int{}
	for _, r := range spec.References {
		byRef[r.Reference] = len(r.LineIDs)
	}
	require.Equal(t, map[string]int{"BANK-A": 2, "BANK-B": 1}, byRef)

	// Rules with no identity pass need no snapshot, and refuse one.
	n := newMFX(t, engineRunRules, []domain.BankLine{engBank("A", "1")}, []domain.BookItem{engBook("A", "1")})
	_, err = n.st.IdentitySpec(n.ctx, n.tenant, n.sc.run.RunID)
	require.ErrorIs(t, err, domain.ErrIdentityNotNeeded)
	_, _, err = n.st.FreezeIdentitySnapshot(n.ctx, n.tenant, n.sc.run.RunID, "freezer-1", domain.IdentityFreeze{})
	require.ErrorIs(t, err, domain.ErrIdentityNotNeeded)
}

func TestIdentity_FreezeKeepsOnlyEvidenceThatAgreesWithTheFrozenRun(t *testing.T) {
	good, odd, partial := engBook("G", "100"), engBook("O", "200"), engBook("P", "300")
	lGood, lOdd := engBank("BANK-G", "100"), engBank("BANK-O", "200")
	items := []domain.BookItem{good, odd, partial}
	m := newIdentityMFX(t, []domain.BankLine{lGood, lOdd}, items)

	in := m.freezeFor(items, idPair{lGood, good, "pay-g", "PI-G"}, idPair{lOdd, odd, "pay-o", "PI-O"})
	// The odd journal's offered amount differs from what the run froze: its origin is dropped (never matchable by identity).
	for i := range in.Origins {
		if in.Origins[i].JournalID == odd.JournalID {
			in.Origins[i].Amount = exact.Must("201")
		}
	}
	// A record the run never froze, and an alias for a reference the line does not carry, are not evidence.
	in.Origins = append(in.Origins, domain.IdentityOriginInput{RecordID: uuid.NewString(), JournalID: uuid.NewString(),
		Amount: exact.Must("9"), Currency: "EUR", System: "s", ObjectType: "t", ObjectID: "PI-GHOST"})
	in.Aliases = append(in.Aliases, domain.IdentityAlias{LineID: lGood.LineID, Reference: "NOT-THE-REFERENCE", PaymentID: "pay-x",
		SourceReference: "PI-X", EvidenceID: "ev-x"})
	in.Aliases = append(in.Aliases, domain.IdentityAlias{LineID: uuid.NewString(), Reference: "BANK-G", PaymentID: "pay-y",
		SourceReference: "PI-Y", EvidenceID: "ev-y"})
	sum := m.freezeIdentity(in)

	require.Equal(t, 1, sum.OriginCount, "only the journal whose frozen postings all agree keeps an origin; no origin for the rest")
	require.Equal(t, 2, sum.AliasCount, "the two genuine aliases")
	require.Equal(t, 2, sum.ReferencesChecked)

	// Repeat: the stored snapshot, nothing written, whatever it carries.
	again, created, err := m.st.FreezeIdentitySnapshot(m.ctx, m.tenant, m.sc.run.RunID, "other-1", domain.IdentityFreeze{})
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, sum.SnapshotID, again.SnapshotID)
	require.Equal(t, 1, m.count(`SELECT COUNT(*) FROM reconciliation_identity_origins WHERE tenant_id = $1`, m.tenant))
	require.Equal(t, 2, m.count(`SELECT COUNT(*) FROM reconciliation_identity_aliases WHERE tenant_id = $1`, m.tenant))
	got, err := m.st.GetIdentitySnapshot(m.ctx, m.tenant, m.sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, sum.OriginsHash, got.OriginsHash)
}

func TestIdentity_FreezeRefusesAJournalWhosePostingsDisagree(t *testing.T) {
	a := engBook("A", "100")
	b := bookItem(a.JournalID, "40") // second cash posting of the same journal
	l := engBank("BANK-A", "140")
	items := []domain.BookItem{a, b}
	m := newIdentityMFX(t, []domain.BankLine{l}, items)
	in := m.freezeFor(items, idPair{l, a, "pay-a", "PI-A"})
	in.Origins[1].ObjectID = "PI-OTHER" // the journal's two postings name different origins
	sum := m.freezeIdentity(in)
	require.Equal(t, 0, sum.OriginCount)
}

func TestIdentity_WithoutASnapshotThePassIsDormantAndReported(t *testing.T) {
	l := engBank("BANK-A", "100")
	j := engBook("A", "100")
	m := newIdentityMFX(t, []domain.BankLine{l}, []domain.BookItem{j})
	res, err := m.runEngine()
	require.NoError(t, err)
	// The exact-amount-date pass still proposes (it is the pinned rules' second pass); identity reports it did not run.
	require.Len(t, res.SkippedPasses, 1)
	require.Contains(t, res.SkippedPasses[0], "IDENT")
	require.Len(t, res.Matches, 1)
	require.Equal(t, "AMTDATE", res.Matches[0].PassID)
}

func TestIdentity_EngineMatchesTheVerifiedChainAndRecordsTheLink(t *testing.T) {
	// l1/j1: a clean chain -> CONFIRMED. l2/j2: chain agrees but the amount does not -> exception. l3 has an alias but no
	// ledger origin -> stays for the next pass. l4/j4a,j4b: two journals share the origin -> ambiguity.
	l1, l2, l3, l4 := engBank("BANK-1", "100"), engBank("BANK-2", "200"), engBank("BANK-3", "300"), engBank("BANK-4", "400")
	j1, j2, j3 := engBook("GL1", "100"), engBook("GL2", "190"), engBook("GL3", "300")
	j4a, j4b := engBook("GL4A", "400"), engBook("GL4B", "400")
	items := []domain.BookItem{j1, j2, j3, j4a, j4b}
	m := newIdentityMFX(t, []domain.BankLine{l1, l2, l3, l4}, items)
	in := m.freezeFor(items, idPair{l1, j1, "pay-1", "PI-1"}, idPair{l2, j2, "pay-2", "PI-2"}, idPair{l3, j3, "pay-3", "PI-3"}, idPair{l4, j4a, "pay-4", "PI-4"})
	for i := range in.Origins {
		if in.Origins[i].JournalID == j3.JournalID {
			in.Origins[i].System, in.Origins[i].ObjectType, in.Origins[i].ObjectID = "", "", "" // no recorded origin
		}
		if in.Origins[i].JournalID == j4b.JournalID {
			in.Origins[i].System, in.Origins[i].ObjectType, in.Origins[i].ObjectID = "payment-run-svc", "PAYMENT_INSTRUCTION", "PI-4"
		}
	}
	m.freezeIdentity(in)

	res, err := m.runEngine()
	require.NoError(t, err)
	byLine := map[string]domain.EngineRunMatch{}
	for _, mt := range res.Matches {
		byLine[mt.LineID] = mt
	}
	require.Equal(t, "CONFIRMED", byLine[l1.LineID].Status)
	require.Equal(t, "IDENT", byLine[l1.LineID].PassID)
	require.Equal(t, domain.ConfidenceVerifiedIdentity, byLine[l1.LineID].Confidence)
	require.Equal(t, "MATCHED", m.lineStatus(l1.LineID))

	codes := map[string]string{}
	for _, e := range res.Exceptions {
		codes[e.LineID] = e.Code
	}
	require.Equal(t, domain.EngineReasonIdentityMismatch, codes[l2.LineID], "a verified payment posted for another amount is a human's call")
	require.Equal(t, domain.EngineReasonAmbiguousIdentity, codes[l4.LineID])
	require.Equal(t, "EXCEPTION", m.lineStatus(l2.LineID))
	require.Equal(t, "EXCEPTION", m.lineStatus(l4.LineID))

	// l3 had no ledger origin: identity left it, and the later amount/date pass only PROPOSES it.
	require.Equal(t, "AMTDATE", byLine[l3.LineID].PassID)
	require.Equal(t, "PROPOSED", byLine[l3.LineID].Status)

	// The group is automatic with no checker; and the exact link is stored with it.
	g, err := m.st.GetMatchGroup(m.ctx, m.tenant, byLine[l1.LineID].MatchGroupID)
	require.NoError(t, err)
	require.Equal(t, domain.MatchMethodAutomatic, g.Method)
	require.Nil(t, g.DecidedByPrincipalID)
	var payment, source, evHash, originID, journal string
	require.NoError(t, testPool.QueryRow(context.Background(), `
		SELECT payment_id, source_reference, alias_evidence_hash, origin_id, journal_id FROM bank_match_group_identity_links
		WHERE tenant_id = $1 AND match_group_id = $2::uuid`, m.tenant, g.MatchGroupID).Scan(&payment, &source, &evHash, &originID, &journal))
	require.Equal(t, []string{"pay-1", "PI-1", "hash-pay-1", "PI-1", j1.JournalID}, []string{payment, source, evHash, originID, journal})
	require.Equal(t, 1, m.count(`SELECT COUNT(*) FROM bank_match_group_identity_links WHERE tenant_id = $1`, m.tenant),
		"only the identity match has a link")

	// A second run records nothing and writes no second link.
	again, err := m.runEngine()
	require.NoError(t, err)
	require.Empty(t, again.Matches)
	require.Equal(t, 1, m.count(`SELECT COUNT(*) FROM bank_match_group_identity_links WHERE tenant_id = $1`, m.tenant))
}

func TestIdentity_ProposeActionKeepsAHumanInTheLoop(t *testing.T) {
	l, j := engBank("BANK-1", "100"), engBook("GL1", "100")
	m := newMFX(t, `{"schema":1,"passes":[{"id":"IDENT","kind":"STABLE_IDENTITY","action":"PROPOSE"}],"ambiguity":"LEAVE_UNMATCHED"}`,
		[]domain.BankLine{l}, []domain.BookItem{j})
	m.freezeIdentity(m.freezeFor([]domain.BookItem{j}, idPair{l, j, "pay-1", "PI-1"}))
	res, err := m.runEngine()
	require.NoError(t, err)
	require.Len(t, res.Matches, 1)
	require.Equal(t, "PROPOSED", res.Matches[0].Status)
	require.Equal(t, "PENDING_CONFIRMATION", m.lineStatus(l.LineID))
}

func TestRecordEngineMatch_IdentityPathIsStrict(t *testing.T) {
	l1, l2 := engBank("BANK-1", "100"), engBank("BANK-2", "100")
	j1, j2, j9 := engBook("GL1", "100"), engBook("GL2", "100"), engBook("GL9", "100")
	items := []domain.BookItem{j1, j2, j9}
	m := newIdentityMFX(t, []domain.BankLine{l1, l2}, items)
	rec := func(fromWindow bool, line domain.BankLine, journal domain.BookItem) error {
		_, _, err := m.st.RecordEngineMatch(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
			RuleVersionID: m.pin.RuleVersionID, RulesSHA256: m.pin.RulesSHA256, PassID: "IDENT", Confidence: domain.ConfidenceVerifiedIdentity,
			FromWindow: fromWindow, LineIDs: []string{line.LineID},
			Refs: []domain.MatchGroupRef{{RefType: domain.MatchRefJournal, RefID: journal.JournalID, Amount: journal.Amount}}})
		return err
	}
	// No snapshot yet: nothing is identity.
	require.ErrorIs(t, rec(false, l1, j1), domain.ErrIdentitySnapshotNotFrozen)

	m.freezeIdentity(m.freezeFor(items, idPair{l1, j1, "pay-1", "PI-1"}, idPair{l2, j2, "pay-2", "PI-2"}))
	// The right amount and the same currency are not enough: the chain must be proven.
	require.ErrorIs(t, rec(false, l1, j2), domain.ErrEngineMatchInvalid, "j2's origin is another payment's instruction")
	require.ErrorIs(t, rec(false, l1, j9), domain.ErrEngineMatchInvalid, "j9 has no recorded origin")
	require.ErrorIs(t, rec(true, l1, j1), domain.ErrEngineMatchPassAction, "an identity match never comes from the window")
	// Another pass cannot claim the identity class, nor identity another's.
	_, _, err := m.st.RecordEngineMatch(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
		RuleVersionID: m.pin.RuleVersionID, RulesSHA256: m.pin.RulesSHA256, PassID: "AMTDATE", Confidence: domain.ConfidenceVerifiedIdentity,
		LineIDs: []string{l1.LineID}, Refs: []domain.MatchGroupRef{{RefType: domain.MatchRefJournal, RefID: j1.JournalID, Amount: j1.Amount}}})
	require.ErrorIs(t, err, domain.ErrEngineMatchInvalid)
	require.Equal(t, 0, m.groups())

	require.NoError(t, rec(false, l1, j1))
	require.Equal(t, 1, m.groups())
	require.Equal(t, 1, m.count(`SELECT COUNT(*) FROM bank_match_group_identity_links WHERE tenant_id = $1`, m.tenant))
	// A retry of the identical match writes nothing more.
	require.NoError(t, rec(false, l1, j1))
	require.Equal(t, 1, m.groups())
	require.Equal(t, 1, m.count(`SELECT COUNT(*) FROM bank_match_group_identity_links WHERE tenant_id = $1`, m.tenant))
}

func TestIdentity_EvidenceIsAppendOnlyAndTenantIsolated(t *testing.T) {
	l, j := engBank("BANK-1", "100"), engBook("GL1", "100")
	m := newIdentityMFX(t, []domain.BankLine{l}, []domain.BookItem{j})
	m.freezeIdentity(m.freezeFor([]domain.BookItem{j}, idPair{l, j, "pay-1", "PI-1"}))
	res, err := m.runEngine()
	require.NoError(t, err)
	require.Len(t, res.Matches, 1)

	for _, sql := range []string{
		`UPDATE reconciliation_identity_snapshots SET frozen_by = 'x'`, `DELETE FROM reconciliation_identity_snapshots`,
		`UPDATE reconciliation_identity_origins SET origin_id = 'x'`, `DELETE FROM reconciliation_identity_origins`,
		`UPDATE reconciliation_identity_aliases SET payment_id = 'x'`, `DELETE FROM reconciliation_identity_aliases`,
		`UPDATE bank_match_group_identity_links SET payment_id = 'x'`, `DELETE FROM bank_match_group_identity_links`,
	} {
		_, err := testPool.Exec(context.Background(), sql)
		require.Error(t, err, sql)
		require.Contains(t, err.Error(), "append-only", sql)
	}

	// Another tenant sees nothing.
	other := uuid.NewString()
	_, err = m.st.GetIdentitySnapshot(m.ctx, other, m.sc.run.RunID)
	require.Error(t, err)
}

func TestIdentity_ALinkMustTieAnIdentityGroupToItsOwnSnapshot(t *testing.T) {
	// A group made by another pass cannot carry an identity link, by any route (raw SQL included).
	l, j := engBank("BANK-1", "100"), engBook("BANK-1", "100")
	m := newIdentityMFX(t, []domain.BankLine{l}, []domain.BookItem{j})
	snap := m.freezeIdentity(m.freezeFor([]domain.BookItem{j}, idPair{l, j, "pay-1", "PI-1"}))
	_, _, err := m.st.RecordEngineMatch(m.ctx, m.tenant, m.sc.run.RunID, "preparer-1", newCorr(), domain.EngineMatch{
		RuleVersionID: m.pin.RuleVersionID, RulesSHA256: m.pin.RulesSHA256, PassID: "AMTDATE", Confidence: domain.ConfidenceExactAmountDate,
		LineIDs: []string{l.LineID}, Refs: []domain.MatchGroupRef{{RefType: domain.MatchRefJournal, RefID: j.JournalID, Amount: j.Amount}}})
	require.NoError(t, err)
	var gid string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT match_group_id::text FROM bank_match_groups WHERE tenant_id = $1`, m.tenant).Scan(&gid))
	_, err = testPool.Exec(context.Background(), `
		INSERT INTO bank_match_group_identity_links (match_group_id, tenant_id, run_id, snapshot_id, statement_line_id, journal_id, payment_id,
			source_reference, alias_evidence_id, origin_system, origin_type, origin_id)
		VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5::uuid, 'j', 'p', 's', 'e', 'o', 't', 'i')`, gid, m.tenant, m.sc.run.RunID, snap.SnapshotID, l.LineID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "VERIFIED_IDENTITY")
}

func TestIdentity_ATamperedSnapshotIsNeverUsed(t *testing.T) {
	l, j := engBank("BANK-1", "100"), engBook("GL1", "100")
	m := newIdentityMFX(t, []domain.BankLine{l}, []domain.BookItem{j})
	m.freezeIdentity(m.freezeFor([]domain.BookItem{j}, idPair{l, j, "pay-1", "PI-1"}))
	ctx := context.Background()
	_, err := testPool.Exec(ctx, `ALTER TABLE reconciliation_identity_origins DISABLE TRIGGER trg_reject_identity_mutation`)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, `UPDATE reconciliation_identity_origins SET origin_id = 'PI-FORGED' WHERE tenant_id = $1`, m.tenant)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, `ALTER TABLE reconciliation_identity_origins ENABLE TRIGGER trg_reject_identity_mutation`)
	require.NoError(t, err)
	_, err = m.runEngine()
	require.ErrorIs(t, err, domain.ErrIdentityIntegrity)
	require.Equal(t, 0, m.groups())
}

func TestIdentity_FreezeRefusesAJournalWithAPostingNotOffered(t *testing.T) {
	a := engBook("A", "100")
	b := bookItem(a.JournalID, "40") // the run froze two cash postings of this journal
	l := engBank("BANK-A", "140")
	items := []domain.BookItem{a, b}
	m := newIdentityMFX(t, []domain.BankLine{l}, items)
	in := m.freezeFor(items, idPair{l, a, "pay-a", "PI-A"})
	in.Origins = in.Origins[:1] // the ledger answered for only one of them
	sum := m.freezeIdentity(in)
	require.Equal(t, 0, sum.OriginCount, "a journal not fully accounted for is never matchable by identity")
}
