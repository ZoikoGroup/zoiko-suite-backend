package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-04b: RunMatchingEngine runs the pinned rules' exact passes over the run's
// frozen populations and records every unique match through the BR-04a path
// (recordEngineMatchTx), all in ONE transaction: either the whole outcome is
// recorded or none of it is.
//
//   - Deterministic: the plan (domain.PlanExactMatches) depends only on the
//     candidate sets and the pinned rules.
//   - Idempotent: only UNMATCHED lines are candidates and a journal claimed by
//     a live group is not, so a second run finds nothing left to do and
//     records nothing; a replay with the same Idempotency-Key returns the first
//     answer.
//   - Safe against concurrent humans: the candidate lines are locked FOR UPDATE
//     before planning and the run is share-locked, so nobody certifies,
//     supersedes or matches them underneath the plan. A journal claimed by a
//     concurrent matcher on other lines trips the one-active-claim index and
//     the run fails closed (nothing recorded); the caller retries.
//   - Identity: the preparer is the human who ran it, the executor is the
//     service's configured engine identity; neither is a request field of the
//     engine itself.

var journalUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// RunMatchingEngine returns what the run recorded now.
func (s *PgStore) RunMatchingEngine(ctx context.Context, tenantID, runID, preparer, correlationID string) (*domain.EngineRunResult, error) {
	engine := strings.TrimSpace(s.engineIdentity)
	if engine == "" {
		return nil, domain.ErrEngineIdentityNotConfigured
	}
	preparer = strings.TrimSpace(preparer)
	if preparer == "" || preparer == engine {
		return nil, domain.ErrEngineMatchInvalid
	}
	var result *domain.EngineRunResult
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		r, err := s.runMatchingEngineTx(ctx, tx, tenantID, runID, preparer, engine, correlationID)
		result = r
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return result, nil
}

func (s *PgStore) runMatchingEngineTx(ctx context.Context, tx pgx.Tx, tenantID, runID, preparer, engine, correlationID string) (*domain.EngineRunResult, error) {
	// 1. The run, share-locked: it cannot be certified or superseded while the
	// engine writes.
	var entity, status string
	var superseded bool
	var populationID *string
	err := tx.QueryRow(ctx, `
		SELECT legal_entity_id::text, status, superseded_by_run_id IS NOT NULL, population_id::text
		FROM reconciliation_runs WHERE run_id = $1::uuid AND tenant_id = $2 FOR SHARE`, runID, tenantID).
		Scan(&entity, &status, &superseded, &populationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRunNotFound
	}
	if err != nil {
		return nil, err
	}
	switch status {
	case "CERTIFIED", "SUPERSEDED", "FAILED", "REPERFORMED":
		return nil, domain.ErrRunInvalidTransition
	}
	if superseded {
		return nil, domain.ErrRunInvalidTransition
	}
	pin, err := loadPin(ctx, tx, tenantID, runID)
	if err != nil {
		return nil, err
	}
	if populationID == nil {
		return nil, domain.ErrRunPopulationNotFrozen
	}
	v, err := scanRuleVersion(tx.QueryRow(ctx, `SELECT `+ruleVersionColumns+` FROM matching_rule_versions
		WHERE rule_version_id = $1::uuid AND tenant_id = $2`, pin.RuleVersionID, tenantID))
	if err != nil {
		return nil, err // includes ErrMatchingRulesIntegrity
	}
	if v.RulesSHA256 != pin.RulesSHA256 {
		return nil, domain.ErrMatchingRulesIntegrity
	}

	// 2. Candidates. Bank: the run's frozen lines still UNMATCHED, locked in id
	// order. Book: the frozen postings of the run, netted per journal, minus
	// journals a live group already holds.
	bank, err := engineBankCandidates(ctx, tx, tenantID, *populationID, entity)
	if err != nil {
		return nil, err
	}
	book, err := engineBookCandidates(ctx, tx, tenantID, *populationID)
	if err != nil {
		return nil, err
	}

	// 2b. The identity snapshot (BR-04e), when the rules have a STABLE_IDENTITY pass and the run froze one. Without one the
	// pass stays dormant and says so.
	var identity *domain.IdentitySnapshot
	for _, p := range v.Rules.Passes {
		if p.Kind != domain.PassStableIdentity {
			continue
		}
		if _, snap, err := loadIdentitySnapshotTx(ctx, tx, tenantID, runID); errors.Is(err, domain.ErrIdentitySnapshotNotFrozen) {
			identity = nil
		} else if err != nil {
			return nil, err
		} else {
			identity = snap
		}
		break
	}

	// 3. Plan.
	plan := domain.PlanMatches(v.Rules, bank.lines, book, identity)

	// 3b. The tolerance pass (BR-04c) runs after every exact pass, over the lines they left, and only against a frozen
	// candidate window. Without one (no tolerance pass, a tolerance of zero days, or no window frozen yet) it stays dormant.
	var skipped []string
	if tp, ok := tolerancePass(v.Rules); ok {
		if win, items, err := loadCandidateWindowTx(ctx, tx, tenantID, runID); errors.Is(err, domain.ErrCandidateWindowNotFrozen) {
			skipped = append(skipped, tp.ID+": no candidate window is frozen for this run (zero-day tolerance, or freeze it first)")
		} else if err != nil {
			return nil, err
		} else {
			held, err := heldJournalsTx(ctx, tx, tenantID, items)
			if err != nil {
				return nil, err
			}
			used := map[string]bool{}
			for _, m := range plan.Matches {
				used[m.LineID] = true
			}
			for _, e := range plan.Exceptions {
				used[e.LineID] = true
			}
			var left []domain.EngineBankLine
			for _, b := range bank.lines {
				if !used[b.ID] {
					left = append(left, b)
				}
			}
			tplan := domain.PlanToleranceMatches(tp, win.ToleranceDays, left, domain.WindowCandidates(items, held))
			plan.Matches = append(plan.Matches, tplan.Matches...)
			plan.Exceptions = append(plan.Exceptions, tplan.Exceptions...)
			skipped = append(skipped, tplan.SkippedPasses...)
		}
	}
	plan.SkippedPasses = append(plan.SkippedPasses, skipped...)

	// 4. Record. Matches first, then exceptions.
	res := &domain.EngineRunResult{
		RunID: runID, RuleVersionID: pin.RuleVersionID, RuleVersion: pin.RuleVersion, RulesSHA256: pin.RulesSHA256,
		EligibleBankLines: plan.EligibleBankLines, EligibleBookJournals: plan.EligibleBookJournals,
		BookDuplicateJournals: plan.BookDuplicateJournals, SkippedPasses: plan.SkippedPasses,
		Matches: []domain.EngineRunMatch{}, Exceptions: []domain.EngineRunException{},
	}
	for _, m := range plan.Matches {
		em := domain.EngineMatch{
			RuleVersionID: pin.RuleVersionID, RulesSHA256: pin.RulesSHA256, PassID: m.PassID, Confidence: m.Confidence,
			LineIDs:    []string{m.LineID},
			Refs:       []domain.MatchGroupRef{{RefType: domain.MatchRefJournal, RefID: m.JournalID, Amount: m.Amount}},
			FromWindow: m.FromWindow,
		}
		ids, err := engineLineIDs(em.LineIDs)
		if err != nil {
			return nil, err
		}
		refs, err := engineRefs(em.Refs)
		if err != nil {
			return nil, err
		}
		g, created, err := s.recordEngineMatchTx(ctx, tx, tenantID, runID, preparer, engine, correlationID, em, ids, refs)
		if err != nil {
			return nil, fmt.Errorf("pass %s, line %s, journal %s: %w", m.PassID, m.LineID, m.JournalID, err)
		}
		if created {
			res.Matches = append(res.Matches, domain.EngineRunMatch{
				MatchGroupID: g.MatchGroupID, PassID: m.PassID, Confidence: m.Confidence, Status: string(g.Status),
				LineID: m.LineID, JournalID: m.JournalID, Amount: m.Amount})
		}
	}
	now := time.Now().UTC()
	for _, e := range plan.Exceptions {
		reason := fmt.Sprintf("AUTO_MATCH %s (pass %s, rules v%d): %s", e.Code, e.PassID, pin.RuleVersion, e.Detail)
		var legalEntityID, corr string
		err := tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'EXCEPTION', exception_reason = $1, flagged_by_principal_id = $2, flagged_at = $3
			WHERE tenant_id = $4 AND statement_line_id::text = $5 AND status = 'UNMATCHED'
			RETURNING legal_entity_id::text, COALESCE(correlation_id, '')`,
			reason, engine, now, tenantID, e.LineID).Scan(&legalEntityID, &corr)
		if errors.Is(err, pgx.ErrNoRows) {
			// Matched by this same run an instant ago cannot happen (the plan
			// never both matches and excepts a line); a line that left
			// UNMATCHED some other way is no longer ours to flag.
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := s.enqueueReconciliationEvent(ctx, tx, "exception.raised", "reconciliation.exception.raised",
			tenantID, legalEntityID, e.LineID, engine, corr, map[string]any{
				"statement_line_id": e.LineID,
				"reason":            reason,
			}); err != nil {
			return nil, err
		}
		res.Exceptions = append(res.Exceptions, domain.EngineRunException{LineID: e.LineID, PassID: e.PassID, Code: e.Code, Detail: e.Detail})
	}
	return res, nil
}

type engineBank struct {
	lines []domain.EngineBankLine
}

func engineBankCandidates(ctx context.Context, tx pgx.Tx, tenantID, populationID, entity string) (*engineBank, error) {
	rows, err := tx.Query(ctx, `
		SELECT sl.statement_line_id::text, COALESCE(sl.bank_reference, ''), sl.amount::text, sl.currency_code, sl.statement_date::text
		FROM reconciliation_population_lines pl
		JOIN statement_lines sl ON sl.tenant_id = pl.tenant_id AND sl.statement_line_id = pl.statement_line_id
		WHERE pl.tenant_id = $1 AND pl.population_id = $2::uuid AND pl.included
		  AND sl.status = 'UNMATCHED' AND sl.legal_entity_id::text = $3
		ORDER BY sl.statement_line_id
		FOR UPDATE OF sl`, tenantID, populationID, entity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &engineBank{}
	for rows.Next() {
		var l domain.EngineBankLine
		var amount string
		if err := rows.Scan(&l.ID, &l.Reference, &amount, &l.Currency, &l.Date); err != nil {
			return nil, err
		}
		if l.Amount, err = exact.Parse(amount); err != nil {
			return nil, fmt.Errorf("statement line %s amount %q: %w", l.ID, amount, err)
		}
		out.lines = append(out.lines, l)
	}
	return out, rows.Err()
}

func engineBookCandidates(ctx context.Context, tx pgx.Tx, tenantID, populationID string) ([]domain.EngineBookJournal, error) {
	rows, err := tx.Query(ctx, `
		SELECT b.journal_id, MIN(b.reference), COUNT(DISTINCT b.reference), SUM(b.amount)::text,
		       COUNT(DISTINCT b.currency), MIN(b.currency), MIN(b.transaction_date)::text, COUNT(DISTINCT b.transaction_date)
		FROM reconciliation_book_population_lines b
		WHERE b.tenant_id = $1 AND b.population_id = $2::uuid
		  AND NOT EXISTS (
		      SELECT 1 FROM bank_match_group_book_items i
		      WHERE i.tenant_id = b.tenant_id AND i.ref_type = 'JOURNAL' AND i.active AND i.ref_id = lower(b.journal_id))
		GROUP BY b.journal_id
		ORDER BY b.journal_id`, tenantID, populationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.EngineBookJournal
	for rows.Next() {
		var id, ref, amount, currency, date string
		var refs, currencies, dates int
		if err := rows.Scan(&id, &ref, &refs, &amount, &currencies, &currency, &date, &dates); err != nil {
			return nil, err
		}
		id = strings.ToLower(id)
		if !journalUUIDRe.MatchString(id) {
			continue // a group can only name a journal by UUID: not matchable
		}
		j := domain.EngineBookJournal{JournalID: id, Reference: ref, Currency: currency, Date: date}
		if refs != 1 {
			j.Reference = ""
		}
		if dates != 1 {
			j.Date = ""
		}
		if currencies != 1 {
			j.Currency = ""
		}
		if j.Amount, err = exact.Parse(amount); err != nil {
			return nil, fmt.Errorf("journal %s amount %q: %w", id, amount, err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// tolerancePass is the rule set's date-tolerance pass, if it has one (a rule set has at most one).
func tolerancePass(r domain.MatchingRules) (domain.MatchingPass, bool) { return r.TolerancePass() }
