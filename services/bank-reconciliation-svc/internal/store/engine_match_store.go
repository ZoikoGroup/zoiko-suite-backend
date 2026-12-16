package store

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-04a: RecordEngineMatch records a match the matching engine (BR-04b) has
// ALREADY DETERMINED. It generates no candidates and decides nothing: it
// checks that the match agrees with the run's pin and frozen populations,
// then writes the group, the line changes and the events in one transaction.
//
// Identity (user decision 2026-12-03): the group's proposed_by is the human
// the matching ran for (prepared_by); executed_by is this service's own
// configured identity, never a field of the request; decided_by is the human
// checker, and is null only for a match the rules confirmed themselves.

// RecordEngineMatch returns the group and whether it was created now; an
// identical match already recorded (a retry) returns the existing group and
// writes nothing.
func (s *PgStore) RecordEngineMatch(ctx context.Context, tenantID, runID, preparer, correlationID string, m domain.EngineMatch) (*domain.MatchGroup, bool, error) {
	engine := strings.TrimSpace(s.engineIdentity)
	if engine == "" {
		return nil, false, domain.ErrEngineIdentityNotConfigured
	}
	preparer = strings.TrimSpace(preparer)
	if preparer == "" || preparer == engine {
		// The preparer is a human on whose behalf the engine ran; the engine
		// cannot be its own preparer.
		return nil, false, domain.ErrEngineMatchInvalid
	}
	lineIDs, err := engineLineIDs(m.LineIDs)
	if err != nil {
		return nil, false, err
	}
	refs, err := engineRefs(m.Refs)
	if err != nil {
		return nil, false, err
	}

	var group *domain.MatchGroup
	created := false
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		g, c, err := s.recordEngineMatchTx(ctx, tx, tenantID, runID, preparer, engine, correlationID, m, lineIDs, refs)
		group, created = g, c
		return err
	})
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return group, created, nil
}

func engineLineIDs(in []string) ([]string, error) {
	if len(in) < 1 || len(in) > domain.MaxMatchGroupLines {
		return nil, domain.ErrInvalidMatchGroupRequest
	}
	seen := map[string]bool{}
	ids := make([]string, len(in))
	for i, id := range in {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" || seen[id] {
			return nil, domain.ErrInvalidMatchGroupRequest
		}
		seen[id], ids[i] = true, id
	}
	sort.Strings(ids)
	return ids, nil
}

func engineRefs(in []domain.MatchGroupRef) ([]bookRef, error) {
	if len(in) < 1 || len(in) > domain.MaxMatchJournals {
		return nil, domain.ErrInvalidMatchGroupRequest
	}
	seen := map[string]bool{}
	out := make([]bookRef, len(in))
	for i, r := range in {
		id := strings.TrimSpace(r.RefID)
		if r.RefType != domain.MatchRefJournal && r.RefType != domain.MatchRefCanonicalTxn {
			return nil, domain.ErrInvalidMatchGroupRequest
		}
		if r.RefType == domain.MatchRefJournal {
			id = strings.ToLower(id)
		}
		if id == "" || r.RefType != in[0].RefType || seen[r.RefType+"|"+id] {
			return nil, domain.ErrInvalidMatchGroupRequest
		}
		seen[r.RefType+"|"+id] = true
		out[i] = bookRef{Type: r.RefType, ID: id, Amount: r.Amount}
	}
	return out, nil
}

func (s *PgStore) recordEngineMatchTx(ctx context.Context, tx pgx.Tx, tenantID, runID, preparer, engine, correlationID string,
	m domain.EngineMatch, ids []string, refs []bookRef) (*domain.MatchGroup, bool, error) {

	// 1. The run: shared-locked so it cannot be certified or superseded while
	// the match is written.
	var entity, status string
	var superseded bool
	var populationID *string
	err := tx.QueryRow(ctx, `
		SELECT legal_entity_id::text, status, superseded_by_run_id IS NOT NULL, population_id::text
		FROM reconciliation_runs WHERE run_id = $1::uuid AND tenant_id = $2 FOR SHARE`, runID, tenantID).
		Scan(&entity, &status, &superseded, &populationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, domain.ErrRunNotFound
	}
	if err != nil {
		return nil, false, err
	}
	switch status {
	case "CERTIFIED", "SUPERSEDED", "FAILED", "REPERFORMED":
		return nil, false, domain.ErrRunInvalidTransition
	}
	if superseded {
		return nil, false, domain.ErrRunInvalidTransition
	}

	// 2. The pin, and agreement of the match with it.
	pin, err := loadPin(ctx, tx, tenantID, runID)
	if err != nil {
		return nil, false, err
	}
	if populationID == nil {
		return nil, false, domain.ErrRunPopulationNotFrozen
	}
	if strings.ToLower(strings.TrimSpace(m.RuleVersionID)) != pin.RuleVersionID || strings.TrimSpace(m.RulesSHA256) != pin.RulesSHA256 {
		return nil, false, domain.ErrEngineMatchRuleMismatch
	}
	v, err := scanRuleVersion(tx.QueryRow(ctx, `SELECT `+ruleVersionColumns+` FROM matching_rule_versions
		WHERE rule_version_id = $1::uuid AND tenant_id = $2`, pin.RuleVersionID, tenantID))
	if err != nil {
		return nil, false, err // includes ErrMatchingRulesIntegrity
	}
	if v.RulesSHA256 != pin.RulesSHA256 {
		return nil, false, domain.ErrMatchingRulesIntegrity
	}
	pass, ok := v.Rules.Pass(m.PassID)
	if !ok {
		return nil, false, domain.ErrEngineMatchInvalid
	}
	class, ok := domain.ConfidenceClassFor(pass.Kind)
	switch {
	case !ok || m.FromWindow != (pass.Kind == domain.PassDateTolerance):
		// A duplicate detector makes no match; a tolerance match is recorded only from the candidate window (BR-04c)
		// and only a tolerance pass may take its counterpart from there.
		return nil, false, domain.ErrEngineMatchPassAction
	case m.Confidence != class:
		return nil, false, domain.ErrEngineMatchInvalid
	}
	// BR-04e: an identity match is recorded only with a link the run's frozen snapshot proves: the line's aliases name exactly
	// one payment and the journal's recorded origin is that payment's instruction. The link is stored with the group.
	var idLink *domain.IdentityLink
	var idSnapshotID string
	if pass.Kind == domain.PassStableIdentity {
		if len(ids) != 1 || len(refs) != 1 || refs[0].Type != domain.MatchRefJournal {
			return nil, false, domain.ErrEngineMatchInvalid
		}
		sum, snap, err := loadIdentitySnapshotTx(ctx, tx, tenantID, runID)
		if err != nil {
			return nil, false, err
		}
		link, ok := domain.ResolveIdentityLink(*snap, ids[0], refs[0].ID)
		if !ok {
			return nil, false, domain.ErrEngineMatchInvalid
		}
		idLink, idSnapshotID = &link, sum.SnapshotID
	}
	groupStatus := domain.MatchGroupConfirmed
	// The pass's EFFECTIVE action, not its text: a version approved before
	// amount-and-date passes were restricted to PROPOSE still cannot confirm.
	if pass.EffectiveAction() == domain.PassActionPropose {
		groupStatus = domain.MatchGroupProposed
	}

	// 3. The bank lines, locked in id order (two matches sharing a line cannot
	// deadlock; the loser sees the line already taken).
	rows, err := tx.Query(ctx, `
		SELECT statement_line_id::text, legal_entity_id::text, bank_account_id::text, amount::text, currency_code,
		       COALESCE(correlation_id, ''), status, statement_date::text, COALESCE(gl_cash_account_code, ''),
		       source_system, COALESCE(source_statement_id, '')
		FROM statement_lines
		WHERE tenant_id = $1 AND statement_line_id::text = ANY($2::text[])
		ORDER BY statement_line_id FOR UPDATE`, tenantID, ids)
	if err != nil {
		return nil, false, err
	}
	var lines []groupLine
	for rows.Next() {
		var l groupLine
		var amount string
		if err := rows.Scan(&l.ID, &l.LegalEntityID, &l.BankAccountID, &amount, &l.Currency, &l.CorrelationID,
			&l.Status, &l.Date, &l.CashAcct, &l.SourceSys, &l.SourceStmt); err != nil {
			rows.Close()
			return nil, false, err
		}
		if l.Amount, err = exact.Parse(amount); err != nil {
			rows.Close()
			return nil, false, fmt.Errorf("statement line %s amount %q: %w", l.ID, amount, err)
		}
		lines = append(lines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(lines) != len(ids) {
		return nil, false, domain.ErrStatementLineNotFound
	}
	var inPop int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM reconciliation_population_lines
		WHERE tenant_id = $1 AND population_id = $2::uuid AND included AND statement_line_id::text = ANY($3::text[])`,
		tenantID, *populationID, ids).Scan(&inPop); err != nil {
		return nil, false, err
	}
	if inPop != len(ids) {
		return nil, false, domain.ErrEngineMatchNotInPopulation
	}

	// 4. A retry of a match already recorded returns it, writing nothing.
	if g, err := s.existingEngineGroup(ctx, tx, tenantID, runID, m.PassID, ids, refs); err != nil || g != nil {
		return g, false, err
	}

	// 5. The lines may still be matched, and agree with each other.
	first := lines[0]
	for _, l := range lines {
		if l.Status != "UNMATCHED" && l.Status != "EXCEPTION" {
			return nil, false, domain.ErrInvalidTransition
		}
		if l.LegalEntityID != entity {
			return nil, false, domain.ErrEngineMatchNotInPopulation
		}
		if l.BankAccountID != first.BankAccountID || l.Currency != first.Currency || l.Date != first.Date ||
			l.CashAcct != first.CashAcct || l.SourceSys != first.SourceSys || l.SourceStmt != first.SourceStmt {
			return nil, false, domain.ErrMatchGroupLinesIncompatible
		}
	}

	// 6. The counterparts are postings of the run's frozen BOOK population,
	// in the lines' currency, for exactly the amount frozen.
	bank, book := new(big.Rat), new(big.Rat)
	for _, l := range lines {
		bank.Add(bank, l.Amount.Rat())
	}
	for _, r := range refs {
		if r.Type != domain.MatchRefJournal {
			return nil, false, domain.ErrEngineMatchNotInPopulation
		}
		if m.FromWindow {
			if err := checkWindowCounterpart(ctx, tx, tenantID, runID, pin, first, r); err != nil {
				return nil, false, err
			}
			book.Add(book, r.Amount.Rat())
			continue
		}
		var count int
		var sum *string
		var currencies int
		var currency *string
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*), SUM(amount)::text, COUNT(DISTINCT currency), MIN(currency)
			FROM reconciliation_book_population_lines
			WHERE tenant_id = $1 AND population_id = $2::uuid AND lower(journal_id) = $3`,
			tenantID, *populationID, r.ID).Scan(&count, &sum, &currencies, &currency); err != nil {
			return nil, false, err
		}
		if count == 0 {
			return nil, false, domain.ErrEngineMatchNotInPopulation
		}
		frozen, err := exact.Parse(*sum)
		if err != nil {
			return nil, false, err
		}
		if frozen.Rat().Cmp(r.Amount.Rat()) != 0 || currencies != 1 || *currency != first.Currency {
			return nil, false, domain.ErrEngineMatchInvalid
		}
		book.Add(book, r.Amount.Rat())
	}
	if bank.Cmp(book) != 0 {
		return nil, false, fmt.Errorf("%w (lines %s, counterparts %s)", domain.ErrMatchGroupTotalsDiffer,
			bank.FloatString(6), book.FloatString(6))
	}

	// 7. Write: the lines, the group, the events — together.
	now := time.Now().UTC()
	var tag interface{ RowsAffected() int64 }
	if groupStatus == domain.MatchGroupConfirmed {
		tag, err = tx.Exec(ctx, `
			UPDATE statement_lines SET status = 'MATCHED', proposed_by_principal_id = $1, proposed_at = $2,
			       matched_by_principal_id = $3, matched_at = $2
			WHERE tenant_id = $4 AND statement_line_id::text = ANY($5::text[]) AND status IN ('UNMATCHED', 'EXCEPTION')`,
			preparer, now, engine, tenantID, ids)
	} else {
		tag, err = tx.Exec(ctx, `
			UPDATE statement_lines SET status = 'PENDING_CONFIRMATION', proposed_by_principal_id = $1, proposed_at = $2
			WHERE tenant_id = $3 AND statement_line_id::text = ANY($4::text[]) AND status IN ('UNMATCHED', 'EXCEPTION')`,
			preparer, now, tenantID, ids)
	}
	if err != nil {
		return nil, false, err
	}
	if int(tag.RowsAffected()) != len(ids) {
		return nil, false, domain.ErrInvalidTransition
	}
	matchLines := make([]matchLine, len(lines))
	for i, l := range lines {
		matchLines[i] = l.matchLine
	}
	gid, err := s.createMatchGroupLinesAs(ctx, tx, tenantID, matchLines, groupStatus, domain.MatchMethodAutomatic, refs, preparer,
		&autoMeta{ExecutedBy: engine, RunID: runID, RuleVersionID: pin.RuleVersionID, RulesSHA256: pin.RulesSHA256,
			PassID: pass.ID, Confidence: class})
	if err != nil {
		return nil, false, err
	}
	if idLink != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO bank_match_group_identity_links (match_group_id, tenant_id, run_id, snapshot_id, statement_line_id, journal_id,
				payment_id, source_reference, alias_evidence_id, alias_evidence_hash, origin_system, origin_type, origin_id)
			VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5::uuid, $6, $7, $8, $9, $10, $11, $12, $13)`,
			gid, tenantID, runID, idSnapshotID, idLink.LineID, idLink.JournalID, idLink.PaymentID, idLink.SourceReference,
			idLink.EvidenceID, idLink.EvidenceHash, idLink.OriginSystem, idLink.OriginType, idLink.OriginID); err != nil {
			return nil, false, err
		}
	}
	if groupStatus == domain.MatchGroupConfirmed {
		var journals []string
		for _, r := range refs {
			journals = append(journals, r.ID)
		}
		for _, l := range lines {
			if err := s.enqueueReconciliationEvent(ctx, tx, "matched", "reconciliation.matched", tenantID, l.LegalEntityID, l.ID,
				engine, l.CorrelationID, map[string]any{"statement_line_id": l.ID, "matched_journal_ids": journals}); err != nil {
				return nil, false, err
			}
		}
	}
	g, err := loadMatchGroupTx(ctx, tx, tenantID, gid)
	return g, err == nil, err
}

// existingEngineGroup finds the live automatic group of this run, made by this
// pass, that has exactly these lines and counterparts (amounts included).
func (s *PgStore) existingEngineGroup(ctx context.Context, tx pgx.Tx, tenantID, runID, passID string, ids []string, refs []bookRef) (*domain.MatchGroup, error) {
	var gid string
	err := tx.QueryRow(ctx, `
		SELECT g.match_group_id::text
		FROM bank_match_groups g JOIN bank_match_group_bank_items b ON b.match_group_id = g.match_group_id
		WHERE g.tenant_id = $1 AND g.run_id = $2::uuid AND g.method = 'AUTOMATIC' AND g.pass_id = $3
		  AND b.statement_line_id::text = $4 AND b.active
		LIMIT 1`, tenantID, runID, passID, ids[0]).Scan(&gid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g, err := loadMatchGroupTx(ctx, tx, tenantID, gid)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, b := range g.BankItems {
		have["L|"+b.StatementLineID] = true
	}
	for _, b := range g.BookItems {
		have["B|"+b.RefType+"|"+strings.ToLower(b.RefID)+"|"+b.Amount.String()] = true
	}
	want := map[string]bool{}
	for _, id := range ids {
		want["L|"+id] = true
	}
	for _, r := range refs {
		want["B|"+r.Type+"|"+r.ID+"|"+r.Amount.String()] = true
	}
	if len(have) != len(want) {
		return nil, nil
	}
	for k := range want {
		if !have[k] {
			return nil, nil
		}
	}
	return g, nil
}
