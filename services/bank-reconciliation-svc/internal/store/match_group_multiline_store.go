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

// BR-03b1: multi-line match groups. A group's lines and counterparts are
// proposed, confirmed, rejected and reversed as one; the lines' own columns
// (status, proposed_by, ...) are the projection existing readers use, kept in
// step inside the same transaction. Locks are always taken on lines ordered
// by id, so two proposals sharing a line cannot deadlock; the loser sees the
// line already pending and is refused.

type groupLine struct {
	matchLine
	Status     string
	Date       string
	CashAcct   string
	SourceSys  string
	SourceStmt string
}

func validateGroupShape(lineIDs []string, refs []domain.MatchGroupRef) error {
	if len(lineIDs) < 2 || len(lineIDs) > domain.MaxMatchGroupLines ||
		len(refs) < 1 || len(refs) > domain.MaxMatchJournals {
		return domain.ErrInvalidMatchGroupRequest
	}
	seen := map[string]bool{}
	for _, id := range lineIDs {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" || seen[id] {
			return domain.ErrInvalidMatchGroupRequest
		}
		seen[id] = true
	}
	seen = map[string]bool{}
	for _, r := range refs {
		key := r.RefType + "|" + strings.ToLower(strings.TrimSpace(r.RefID))
		if strings.TrimSpace(r.RefID) == "" || r.RefType != refs[0].RefType || seen[key] ||
			(r.RefType != domain.MatchRefJournal && r.RefType != domain.MatchRefCanonicalTxn) {
			return domain.ErrInvalidMatchGroupRequest
		}
		seen[key] = true
	}
	return nil
}

// ProposeMatchGroup proposes one group over several statement lines and their
// counterparts (the caller has verified each counterpart and its amount
// against its owner). Every line must be UNMATCHED or EXCEPTION, share legal
// entity, bank account, currency, statement date, cash account, source
// statement and frozen population, and the totals must agree exactly. All
// lines move to PENDING_CONFIRMATION together or none does.
func (s *PgStore) ProposeMatchGroup(ctx context.Context, tenantID string, lineIDs []string, refs []domain.MatchGroupRef, proposedBy string) (*domain.MatchGroup, error) {
	if err := validateGroupShape(lineIDs, refs); err != nil {
		return nil, err
	}
	ids := make([]string, len(lineIDs))
	for i, id := range lineIDs {
		ids[i] = strings.ToLower(strings.TrimSpace(id))
	}
	sort.Strings(ids)
	var group *domain.MatchGroup
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT statement_line_id::text, legal_entity_id::text, bank_account_id::text, amount::text, currency_code,
			       COALESCE(correlation_id, ''), status, statement_date::text, COALESCE(gl_cash_account_code, ''),
			       source_system, COALESCE(source_statement_id, '')
			FROM statement_lines
			WHERE tenant_id = $1 AND statement_line_id::text = ANY($2::text[])
			ORDER BY statement_line_id FOR UPDATE`, tenantID, ids)
		if err != nil {
			return err
		}
		var lines []groupLine
		for rows.Next() {
			var l groupLine
			var amount string
			if err := rows.Scan(&l.ID, &l.LegalEntityID, &l.BankAccountID, &amount, &l.Currency, &l.CorrelationID,
				&l.Status, &l.Date, &l.CashAcct, &l.SourceSys, &l.SourceStmt); err != nil {
				rows.Close()
				return err
			}
			if l.Amount, err = exact.Parse(amount); err != nil {
				rows.Close()
				return fmt.Errorf("statement line %s amount %q: %w", l.ID, amount, err)
			}
			lines = append(lines, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(lines) != len(ids) {
			return domain.ErrStatementLineNotFound
		}
		first := lines[0]
		for _, l := range lines {
			if l.Status != "UNMATCHED" && l.Status != "EXCEPTION" {
				return domain.ErrInvalidTransition
			}
			if l.LegalEntityID != first.LegalEntityID || l.BankAccountID != first.BankAccountID || l.Currency != first.Currency ||
				l.Date != first.Date || l.CashAcct != first.CashAcct || l.SourceSys != first.SourceSys || l.SourceStmt != first.SourceStmt {
				return domain.ErrMatchGroupLinesIncompatible
			}
		}
		// One frozen population: every line is in exactly the same runs'
		// populations (a line outside this run's, or in another, cannot join).
		pops, err := tx.Query(ctx, `
			SELECT statement_line_id::text, population_id::text FROM reconciliation_population_lines
			WHERE tenant_id = $1 AND statement_line_id::text = ANY($2::text[]) AND included`, tenantID, ids)
		if err != nil {
			return err
		}
		byLine := map[string][]string{}
		for pops.Next() {
			var lid, pid string
			if err := pops.Scan(&lid, &pid); err != nil {
				pops.Close()
				return err
			}
			byLine[lid] = append(byLine[lid], pid)
		}
		pops.Close()
		if err := pops.Err(); err != nil {
			return err
		}
		key := func(l string) string {
			p := append([]string(nil), byLine[l]...)
			sort.Strings(p)
			return strings.Join(p, ",")
		}
		for _, l := range lines {
			if key(l.ID) != key(first.ID) {
				return domain.ErrMatchGroupLinesIncompatible
			}
		}

		bank, book := new(big.Rat), new(big.Rat)
		for _, l := range lines {
			bank.Add(bank, l.Amount.Rat())
		}
		bookRefs := make([]bookRef, len(refs))
		for i, r := range refs {
			book.Add(book, r.Amount.Rat())
			id := strings.TrimSpace(r.RefID)
			if r.RefType == domain.MatchRefJournal {
				id = strings.ToLower(id)
			}
			bookRefs[i] = bookRef{Type: r.RefType, ID: id, Amount: r.Amount}
		}
		if bank.Cmp(book) != 0 {
			return fmt.Errorf("%w (lines %s, counterparts %s)", domain.ErrMatchGroupTotalsDiffer,
				bank.FloatString(6), book.FloatString(6))
		}

		tag, err := tx.Exec(ctx, `
			UPDATE statement_lines
			SET status = 'PENDING_CONFIRMATION', proposed_by_principal_id = $1, proposed_at = $2
			WHERE tenant_id = $3 AND statement_line_id::text = ANY($4::text[]) AND status IN ('UNMATCHED', 'EXCEPTION')`,
			proposedBy, time.Now().UTC(), tenantID, ids)
		if err != nil {
			return err
		}
		if int(tag.RowsAffected()) != len(ids) {
			return domain.ErrInvalidTransition
		}
		matchLines := make([]matchLine, len(lines))
		for i, l := range lines {
			matchLines[i] = l.matchLine
		}
		gid, err := s.createMatchGroupLines(ctx, tx, tenantID, matchLines, domain.MatchGroupProposed,
			domain.MatchMethodMakerChecker, bookRefs, proposedBy)
		if err != nil {
			return err
		}
		g, err := loadMatchGroupTx(ctx, tx, tenantID, gid)
		group = g
		return err
	}, func() (int, any) { return 201, group })
	if err != nil {
		return nil, mapPgError(err)
	}
	return group, nil
}

func loadMatchGroupTx(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.MatchGroup, error) {
	var g domain.MatchGroup
	err := scanMatchGroup(tx.QueryRow(ctx, `SELECT `+matchGroupColumns+` FROM bank_match_groups
		WHERE match_group_id::text = $1 AND tenant_id = $2`, id, tenantID), &g)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrMatchGroupNotFound
	}
	if err != nil {
		return nil, err
	}
	return &g, loadMatchGroupItems(ctx, tx, &g)
}

// lockGroup loads a group FOR UPDATE and its live lines (locked in id order).
func lockGroup(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.MatchGroup, []matchLine, []string, error) {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM bank_match_groups WHERE match_group_id::text = $1 AND tenant_id = $2 FOR UPDATE`,
		id, tenantID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil, domain.ErrMatchGroupNotFound
	}
	if err != nil {
		return nil, nil, nil, err
	}
	g, err := loadMatchGroupTx(ctx, tx, tenantID, id)
	if err != nil {
		return nil, nil, nil, err
	}
	var lineIDs []string
	for _, b := range g.BankItems {
		lineIDs = append(lineIDs, b.StatementLineID)
	}
	rows, err := tx.Query(ctx, `
		SELECT statement_line_id::text, legal_entity_id::text, bank_account_id::text, amount::text, currency_code,
		       COALESCE(correlation_id, ''), status
		FROM statement_lines WHERE tenant_id = $1 AND statement_line_id::text = ANY($2::text[])
		ORDER BY statement_line_id FOR UPDATE`, tenantID, lineIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	var lines []matchLine
	var statuses []string
	for rows.Next() {
		var l matchLine
		var amount, st string
		if err := rows.Scan(&l.ID, &l.LegalEntityID, &l.BankAccountID, &amount, &l.Currency, &l.CorrelationID, &st); err != nil {
			return nil, nil, nil, err
		}
		if l.Amount, err = exact.Parse(amount); err != nil {
			return nil, nil, nil, err
		}
		lines = append(lines, l)
		statuses = append(statuses, st)
	}
	return g, lines, statuses, rows.Err()
}

func groupJournalIDs(g *domain.MatchGroup) []string {
	var ids []string
	for _, b := range g.BookItems {
		if b.RefType == domain.MatchRefJournal {
			ids = append(ids, b.RefID)
		}
	}
	return ids
}

func validateReason(reason string) error {
	if n := len(strings.TrimSpace(reason)); n < 1 || len(reason) > 500 {
		return domain.ErrMatchGroupReasonInvalid
	}
	return nil
}

// decideGroup is the shared body of confirm, reject and reverse: lock the
// group and its lines, require the group and every line to be in the expected
// state, move the lines and the group, and announce both (the group
// transition, and the per-line facts existing consumers already read).
func (s *PgStore) decideGroup(ctx context.Context, tx pgx.Tx, tenantID, groupID, actorID, reason string, to domain.MatchGroupStatus) (*domain.MatchGroup, error) {
	g, lines, statuses, err := lockGroup(ctx, tx, tenantID, groupID)
	if err != nil {
		return nil, err
	}
	// BR-13: the caller decides the version of the group they read (If-Match), under the row lock. Before the
	// state checks: a group that was already decided is a stale read (412), not an invalid transition.
	if err := domain.CheckExpectedVersion(ctx, g.Version); err != nil {
		return nil, err
	}
	from, lineFrom := domain.MatchGroupProposed, "PENDING_CONFIRMATION"
	if to == domain.MatchGroupReversed {
		from, lineFrom = domain.MatchGroupConfirmed, "MATCHED"
	}
	if g.Status != from {
		return nil, domain.ErrInvalidTransition
	}
	if to == domain.MatchGroupConfirmed && g.ProposedByPrincipalID == actorID {
		return nil, domain.ErrMatchSelfConfirmation
	}
	// BR-04a: the checker of an automatic proposal is a human other than its
	// preparer; the engine's identity (the recorded one, and the configured
	// one) can never be that checker.
	if to == domain.MatchGroupConfirmed && g.Method == domain.MatchMethodAutomatic &&
		((g.ExecutedByPrincipalID != nil && *g.ExecutedByPrincipalID == actorID) ||
			(strings.TrimSpace(s.engineIdentity) != "" && strings.TrimSpace(s.engineIdentity) == actorID)) {
		return nil, domain.ErrMatchSelfConfirmation
	}
	// BR-17g: an automatic proposal is confirmed only while its run can still change. Rejecting one stays
	// allowed, so a checker can always clear a stale proposal.
	if to == domain.MatchGroupConfirmed && g.Method == domain.MatchMethodAutomatic {
		if err := requireLiveRunForAutomaticConfirm(ctx, tx, tenantID, groupID); err != nil {
			return nil, err
		}
	}
	for _, st := range statuses {
		if st != lineFrom {
			return nil, fmt.Errorf("%w (group %s: a line is %s, expected %s)", domain.ErrMatchGroupMissing, groupID, st, lineFrom)
		}
	}
	ids := make([]string, len(lines))
	for i, l := range lines {
		ids[i] = l.ID
	}
	now := time.Now().UTC()
	if to == domain.MatchGroupConfirmed {
		_, err = tx.Exec(ctx, `UPDATE statement_lines SET status = 'MATCHED', matched_by_principal_id = $1, matched_at = $2
			WHERE tenant_id = $3 AND statement_line_id::text = ANY($4::text[])`, actorID, now, tenantID, ids)
	} else {
		_, err = tx.Exec(ctx, `UPDATE statement_lines SET status = 'EXCEPTION', exception_reason = $1, flagged_by_principal_id = $2, flagged_at = $3,
				proposed_journal_id = NULL, proposed_transaction_id = NULL, proposed_by_principal_id = NULL, proposed_at = NULL
			WHERE tenant_id = $4 AND statement_line_id::text = ANY($5::text[])`, reason, actorID, now, tenantID, ids)
		if err == nil {
			// A multi-journal single-line group's allocation rows are only the
			// projection of the live match; the group keeps the history.
			_, err = tx.Exec(ctx, `DELETE FROM statement_line_matched_journals WHERE tenant_id = $1 AND statement_line_id::text = ANY($2::text[])`, tenantID, ids)
		}
	}
	if err != nil {
		return nil, err
	}
	switch to {
	case domain.MatchGroupConfirmed:
		_, err = tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'CONFIRMED', decided_by_principal_id = $2, decided_at = $3
			WHERE match_group_id::text = $1`, groupID, actorID, now)
	case domain.MatchGroupRejected:
		_, err = tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'REJECTED', decided_by_principal_id = $2, decided_at = $3, decision_reason = $4
			WHERE match_group_id::text = $1`, groupID, actorID, now, reason)
	default:
		_, err = tx.Exec(ctx, `UPDATE bank_match_groups SET status = 'REVERSED', reversed_by_principal_id = $2, reversed_at = $3, reversal_reason = $4
			WHERE match_group_id::text = $1`, groupID, actorID, now, reason)
	}
	if err != nil {
		return nil, err
	}
	fact := map[domain.MatchGroupStatus]string{domain.MatchGroupConfirmed: "confirmed", domain.MatchGroupRejected: "rejected", domain.MatchGroupReversed: "reversed"}[to]
	payload := map[string]any{"match_group_id": groupID, "tenant_id": tenantID, "bank_account_id": g.BankAccountID,
		"statement_line_ids": ids, "status": string(to)}
	if len(ids) == 1 {
		payload["statement_line_id"] = ids[0]
	}
	if strings.TrimSpace(reason) != "" {
		payload["reason"] = reason
	}
	if err := s.enqueueReconciliationEvent(ctx, tx, "match-group."+fact, "reconciliation.match-group."+fact,
		tenantID, g.LegalEntityID, groupID, actorID, lines[0].CorrelationID, payload); err != nil {
		return nil, err
	}
	// The per-line facts existing consumers already read.
	for _, l := range lines {
		if to == domain.MatchGroupConfirmed {
			data := map[string]any{"statement_line_id": l.ID}
			if j := groupJournalIDs(g); len(j) > 0 {
				data["matched_journal_ids"] = j
			}
			if err := s.enqueueReconciliationEvent(ctx, tx, "matched", "reconciliation.matched",
				tenantID, l.LegalEntityID, l.ID, actorID, l.CorrelationID, data); err != nil {
				return nil, err
			}
		} else if err := s.enqueueReconciliationEvent(ctx, tx, "exception.raised", "reconciliation.exception.raised",
			tenantID, l.LegalEntityID, l.ID, actorID, l.CorrelationID, map[string]any{"statement_line_id": l.ID, "reason": reason}); err != nil {
			return nil, err
		}
	}
	return loadMatchGroupTx(ctx, tx, tenantID, groupID)
}

func (s *PgStore) runGroupDecision(ctx context.Context, tenantID, groupID, actorID, reason string, to domain.MatchGroupStatus) (*domain.MatchGroup, error) {
	if to != domain.MatchGroupConfirmed {
		if err := validateReason(reason); err != nil {
			return nil, err
		}
	}
	var out *domain.MatchGroup
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		g, err := s.decideGroup(ctx, tx, tenantID, groupID, actorID, reason, to)
		out = g
		return err
	}, func() (int, any) { return 200, out })
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// ConfirmMatchGroup is the checker's decision on a proposed group: another
// principal than the proposer, every line still pending, all lines MATCHED
// together.
func (s *PgStore) ConfirmMatchGroup(ctx context.Context, tenantID, groupID, actorID string) (*domain.MatchGroup, error) {
	return s.runGroupDecision(ctx, tenantID, groupID, actorID, "", domain.MatchGroupConfirmed)
}

// RejectMatchGroup rejects a proposed group with a reason: every line returns
// to the exception queue, the counterparts are released, the group is kept.
func (s *PgStore) RejectMatchGroup(ctx context.Context, tenantID, groupID, actorID, reason string) (*domain.MatchGroup, error) {
	return s.runGroupDecision(ctx, tenantID, groupID, actorID, reason, domain.MatchGroupRejected)
}

// ReverseMatchGroup reverses a confirmed group with a reason (an unmatch of
// the whole group): every line returns to the exception queue, the
// counterparts are released, the group is kept.
func (s *PgStore) ReverseMatchGroup(ctx context.Context, tenantID, groupID, actorID, reason string) (*domain.MatchGroup, error) {
	return s.runGroupDecision(ctx, tenantID, groupID, actorID, reason, domain.MatchGroupReversed)
}

// multiLineGroupOf returns the id of the live group the line belongs to when
// that group has more than one line, else "".
func multiLineGroupOf(ctx context.Context, tx pgx.Tx, tenantID, lineID string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		SELECT b.match_group_id::text FROM bank_match_group_bank_items b
		WHERE b.tenant_id = $1 AND b.statement_line_id::text = $2 AND b.active
		  AND (SELECT COUNT(*) FROM bank_match_group_bank_items x WHERE x.match_group_id = b.match_group_id) > 1`,
		tenantID, lineID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}
