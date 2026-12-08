package store

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-03a: every match is a BankMatchGroup (migration 000024). The statement
// line's matched_*/proposed_* columns stay, as a projection existing readers
// use; the group is the record: its identity, both sides with their amounts,
// who proposed and decided it, and its history (a rejection or an unmatch is
// a transition, never an edit).

// matchLine is what a match path's line update returns: enough to build the
// group without a second read.
type matchLine struct {
	ID, LegalEntityID, BankAccountID, Currency, CorrelationID string
	Amount                                                    exact.Decimal
}

// lineMatchReturning is the RETURNING clause every match path's UPDATE uses.
const lineMatchReturning = `RETURNING statement_line_id::text, legal_entity_id::text, bank_account_id::text,
	amount::text, currency_code, COALESCE(correlation_id, '')`

func scanMatchLine(row pgx.Row) (matchLine, error) {
	var l matchLine
	var amount string
	if err := row.Scan(&l.ID, &l.LegalEntityID, &l.BankAccountID, &amount, &l.Currency, &l.CorrelationID); err != nil {
		return l, err
	}
	d, err := exact.Parse(amount)
	if err != nil {
		return l, fmt.Errorf("statement line %s amount %q: %w", l.ID, amount, err)
	}
	l.Amount = d
	return l, nil
}

// bookRef is one counterpart and the amount allocated to the group.
type bookRef struct {
	Type, ID string
	Amount   exact.Decimal
}

func journalRef(id string, amount exact.Decimal) bookRef {
	return bookRef{Type: domain.MatchRefJournal, ID: strings.ToLower(strings.TrimSpace(id)), Amount: amount}
}

func txnRef(id string, amount exact.Decimal) bookRef {
	return bookRef{Type: domain.MatchRefCanonicalTxn, ID: strings.TrimSpace(id), Amount: amount}
}

// createMatchGroup records a new group for one line, inside the caller's
// transaction (the line's status update and the group stand or fall
// together). status is PROPOSED (maker-checker) or CONFIRMED (a direct
// match). Exclusivity: a counterpart already in an active group, including a
// back-filled double claim the unique index deliberately excludes, refuses the
// claim; two concurrent claims are serialised by that index.
func (s *PgStore) createMatchGroup(ctx context.Context, tx pgx.Tx, tenantID string, l matchLine, status domain.MatchGroupStatus,
	method string, refs []bookRef, actorID string) (string, error) {
	return s.createMatchGroupLines(ctx, tx, tenantID, []matchLine{l}, status, method, refs, actorID)
}

// createMatchGroupLines is createMatchGroup for one or more lines (BR-03b1):
// the lines (already locked and checked by the caller to share entity, account
// and currency) and the counterparts form one group whose totals agree exactly.
func (s *PgStore) createMatchGroupLines(ctx context.Context, tx pgx.Tx, tenantID string, lines []matchLine, status domain.MatchGroupStatus,
	method string, refs []bookRef, actorID string) (string, error) {
	return s.createMatchGroupLinesAs(ctx, tx, tenantID, lines, status, method, refs, actorID, nil)
}

// autoMeta is the identity of an automatic match (BR-04a): the engine's own
// service identity and the pinned rules, pass and confidence that produced it.
// Only RecordEngineMatch builds one; every manual route passes nil, so the
// database's CHECK keeps those columns null for it.
type autoMeta struct {
	ExecutedBy, RunID, RuleVersionID, RulesSHA256, PassID, Confidence string
}

// createMatchGroupLinesAs is createMatchGroupLines with the optional automatic
// identity. A rule-confirmed automatic group (CONFIRMED, meta set) has no human
// decider: decided_by stays null and the rules are the authority.
func (s *PgStore) createMatchGroupLinesAs(ctx context.Context, tx pgx.Tx, tenantID string, lines []matchLine, status domain.MatchGroupStatus,
	method string, refs []bookRef, actorID string, meta *autoMeta) (string, error) {
	if len(refs) == 0 || len(lines) == 0 {
		return "", fmt.Errorf("match group: no counterpart or no line")
	}
	l := lines[0]
	lineIDs := make([]string, len(lines))
	bankRat := new(big.Rat)
	for i, x := range lines {
		lineIDs[i] = x.ID
		bankRat.Add(bankRat, x.Amount.Rat())
	}
	bankTotal, err := exact.FromRat(bankRat)
	if err != nil {
		return "", err
	}
	refType := refs[0].Type
	book := new(big.Rat)
	for _, r := range refs {
		if r.Type != refType {
			return "", fmt.Errorf("match group for line %s: mixed counterpart types", l.ID)
		}
		var claimed bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM bank_match_group_book_items
			               WHERE tenant_id = $1 AND ref_type = $2 AND ref_id = $3 AND active)`,
			tenantID, r.Type, r.ID).Scan(&claimed); err != nil {
			return "", err
		}
		if claimed {
			return "", fmt.Errorf("%w (%s %s)", domain.ErrCounterpartAlreadyMatched, strings.ToLower(r.Type), r.ID)
		}
		book.Add(book, r.Amount.Rat())
	}
	bookTotal, err := exact.FromRat(book)
	if err != nil {
		return "", err
	}
	diff := new(big.Rat).Sub(bankRat, book)
	if diff.Sign() != 0 {
		// The callers verify every counterpart's amount before matching; a
		// difference here is a wiring fault, and BR-03a matches are exact.
		return "", fmt.Errorf("match group for line %s: allocations %s do not equal the lines' total %s", l.ID, bookTotal, bankTotal)
	}
	now := time.Now().UTC()
	var decidedBy any
	var decidedAt any
	if status == domain.MatchGroupConfirmed {
		decidedAt = now
		if meta == nil {
			decidedBy = actorID
		}
	}
	var executedBy, runID, ruleVersionID, rulesSHA, passID, confidence any
	if meta != nil {
		executedBy, runID, ruleVersionID, rulesSHA, passID, confidence = meta.ExecutedBy, meta.RunID, meta.RuleVersionID, meta.RulesSHA256, meta.PassID, meta.Confidence
	}
	var groupID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO bank_match_groups (tenant_id, legal_entity_id, bank_account_id, status, method, book_ref_type,
			currency, bank_total, book_total, difference, proposed_by_principal_id, proposed_at,
			decided_by_principal_id, decided_at, correlation_id,
			executed_by_principal_id, run_id, rule_version_id, rules_sha256, pass_id, confidence)
		VALUES ($1, $2::uuid, $3::uuid, $4, $5, $6, $7, $8::numeric, $9::numeric, 0, $10, $11, $12, $13, NULLIF($14, ''),
			$15, $16::uuid, $17::uuid, $18, $19, $20)
		RETURNING match_group_id::text`,
		tenantID, l.LegalEntityID, l.BankAccountID, string(status), method, refType, l.Currency,
		bankTotal.String(), bookTotal.String(), actorID, now, decidedBy, decidedAt, l.CorrelationID,
		executedBy, runID, ruleVersionID, rulesSHA, passID, confidence).Scan(&groupID); err != nil {
		return "", err
	}
	for _, x := range lines {
		if _, err := tx.Exec(ctx, `
			INSERT INTO bank_match_group_bank_items (match_group_id, tenant_id, statement_line_id, amount, active)
			VALUES ($1::uuid, $2, $3::uuid, $4::numeric, true)`, groupID, tenantID, x.ID, x.Amount.String()); err != nil {
			return "", err
		}
	}
	payloadRefs := make([]map[string]any, 0, len(refs))
	for _, r := range refs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO bank_match_group_book_items (match_group_id, tenant_id, ref_type, ref_id, amount, active)
			VALUES ($1::uuid, $2, $3, $4, $5::numeric, true)`, groupID, tenantID, r.Type, r.ID, r.Amount.String()); err != nil {
			return "", err
		}
		payloadRefs = append(payloadRefs, map[string]any{"ref_type": r.Type, "ref_id": r.ID, "amount": r.Amount})
	}
	payload := map[string]any{
		"match_group_id":     groupID,
		"tenant_id":          tenantID,
		"bank_account_id":    l.BankAccountID,
		"status":             string(status),
		"method":             method,
		"statement_line_ids": lineIDs,
		"book_items":         payloadRefs,
		"currency":           l.Currency,
		"bank_total":         bankTotal,
	}
	eventActor := actorID
	if meta != nil {
		// An automatic match is performed by the engine's service identity;
		// the human on whose behalf it ran is reported as the preparer.
		eventActor = meta.ExecutedBy
		payload["prepared_by"] = actorID
		payload["executed_by"] = meta.ExecutedBy
		payload["run_id"] = meta.RunID
		payload["rule_version_id"] = meta.RuleVersionID
		payload["rules_sha256"] = meta.RulesSHA256
		payload["pass_id"] = meta.PassID
		payload["confidence"] = meta.Confidence
	}
	return groupID, s.enqueueReconciliationEvent(ctx, tx, "match-group.created", "reconciliation.match-group.created",
		tenantID, l.LegalEntityID, groupID, eventActor, l.CorrelationID, payload)
}

// transitionLineGroup moves the line's live group from -> to inside the
// caller's transaction: CONFIRMED (the checker), REJECTED (with reason) or
// REVERSED (an unmatch, with reason). A line in a matched or proposed state
// with no live group is inconsistent data: refused, never guessed around.
func (s *PgStore) transitionLineGroup(ctx context.Context, tx pgx.Tx, tenantID, lineID string, from, to domain.MatchGroupStatus,
	actorID, reason string) error {
	var groupID, legalEntityID, bankAccountID, correlationID string
	err := tx.QueryRow(ctx, `
		SELECT g.match_group_id::text, g.legal_entity_id::text, g.bank_account_id::text, COALESCE(g.correlation_id, '')
		FROM bank_match_groups g
		JOIN bank_match_group_bank_items b ON b.match_group_id = g.match_group_id
		WHERE b.tenant_id = $1 AND b.statement_line_id = $2::uuid AND b.active AND g.status = $3
		FOR UPDATE OF g`, tenantID, lineID, string(from)).Scan(&groupID, &legalEntityID, &bankAccountID, &correlationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w (line %s, expected a %s group)", domain.ErrMatchGroupMissing, lineID, from)
	}
	if err != nil {
		return err
	}
	// BR-17g: the single-line confirm reaches an automatic proposal through here too.
	if to == domain.MatchGroupConfirmed {
		if err := requireLiveRunForAutomaticConfirm(ctx, tx, tenantID, groupID); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	var reasonArg any
	if strings.TrimSpace(reason) != "" {
		reasonArg = reason
	}
	switch to {
	case domain.MatchGroupConfirmed, domain.MatchGroupRejected:
		_, err = tx.Exec(ctx, `
			UPDATE bank_match_groups SET status = $2, decided_by_principal_id = $3, decided_at = $4, decision_reason = $5
			WHERE match_group_id = $1::uuid`, groupID, string(to), actorID, now, reasonArg)
	case domain.MatchGroupReversed:
		_, err = tx.Exec(ctx, `
			UPDATE bank_match_groups SET status = 'REVERSED', reversed_by_principal_id = $2, reversed_at = $3, reversal_reason = $4
			WHERE match_group_id = $1::uuid`, groupID, actorID, now, reasonArg)
	default:
		return fmt.Errorf("match group transition to %s is not supported", to)
	}
	if err != nil {
		return err
	}
	fact := map[domain.MatchGroupStatus]string{domain.MatchGroupConfirmed: "confirmed",
		domain.MatchGroupRejected: "rejected", domain.MatchGroupReversed: "reversed"}[to]
	payload := map[string]any{
		"match_group_id":     groupID,
		"tenant_id":          tenantID,
		"bank_account_id":    bankAccountID,
		"statement_line_id":  lineID,
		"statement_line_ids": []string{lineID},
		"status":             string(to),
	}
	if reasonArg != nil {
		payload["reason"] = reason
	}
	return s.enqueueReconciliationEvent(ctx, tx, "match-group."+fact, "reconciliation.match-group."+fact,
		tenantID, legalEntityID, groupID, actorID, correlationID, payload)
}

const matchGroupColumns = `match_group_id::text, tenant_id::text, legal_entity_id::text, bank_account_id::text, status,
	method, book_ref_type, currency, bank_total::text, book_total::text, difference::text, proposed_by_principal_id,
	proposed_at, decided_by_principal_id, decided_at, decision_reason, reversed_by_principal_id, reversed_at,
	reversal_reason, source, legacy_issue, correlation_id, created_at,
	executed_by_principal_id, run_id::text, rule_version_id::text, rules_sha256, pass_id, confidence, version`

func scanMatchGroup(row pgx.Row, g *domain.MatchGroup) error {
	var bank, book, diff string
	if err := row.Scan(&g.MatchGroupID, &g.TenantID, &g.LegalEntityID, &g.BankAccountID, &g.Status, &g.Method,
		&g.BookRefType, &g.Currency, &bank, &book, &diff, &g.ProposedByPrincipalID, &g.ProposedAt,
		&g.DecidedByPrincipalID, &g.DecidedAt, &g.DecisionReason, &g.ReversedByPrincipalID, &g.ReversedAt,
		&g.ReversalReason, &g.Source, &g.LegacyIssue, &g.CorrelationID, &g.CreatedAt,
		&g.ExecutedByPrincipalID, &g.RunID, &g.RuleVersionID, &g.RulesSHA256, &g.PassID, &g.Confidence, &g.Version); err != nil {
		return err
	}
	for _, p := range []struct {
		dst *exact.Decimal
		v   string
	}{{&g.BankTotal, bank}, {&g.BookTotal, book}, {&g.Difference, diff}} {
		d, err := exact.Parse(p.v)
		if err != nil {
			return fmt.Errorf("match group %s amount %q: %w", g.MatchGroupID, p.v, err)
		}
		*p.dst = d
	}
	return nil
}

func loadMatchGroupItems(ctx context.Context, tx pgx.Tx, g *domain.MatchGroup) error {
	g.BankItems, g.BookItems = []domain.MatchGroupBankItem{}, []domain.MatchGroupBookItem{}
	rows, err := tx.Query(ctx, `SELECT statement_line_id::text, amount::text, active FROM bank_match_group_bank_items
		WHERE match_group_id = $1::uuid ORDER BY statement_line_id`, g.MatchGroupID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var it domain.MatchGroupBankItem
		var amount string
		if err := rows.Scan(&it.StatementLineID, &amount, &it.Active); err != nil {
			rows.Close()
			return err
		}
		if it.Amount, err = exact.Parse(amount); err != nil {
			rows.Close()
			return err
		}
		g.BankItems = append(g.BankItems, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT ref_type, ref_id, amount::text, active, legacy_double_claim FROM bank_match_group_book_items
		WHERE match_group_id = $1::uuid ORDER BY ref_type, ref_id`, g.MatchGroupID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var it domain.MatchGroupBookItem
		var amount string
		if err := rows.Scan(&it.RefType, &it.RefID, &amount, &it.Active, &it.LegacyDoubleClaim); err != nil {
			return err
		}
		if it.Amount, err = exact.Parse(amount); err != nil {
			return err
		}
		g.BookItems = append(g.BookItems, it)
	}
	return rows.Err()
}

// GetMatchGroup is GetMatch (Banking spec BNK-05 queries): one group with both
// sides.
func (s *PgStore) GetMatchGroup(ctx context.Context, tenantID, matchGroupID string) (*domain.MatchGroup, error) {
	var g domain.MatchGroup
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		err := scanMatchGroup(tx.QueryRow(ctx, `SELECT `+matchGroupColumns+` FROM bank_match_groups
			WHERE match_group_id::text = $1 AND tenant_id = $2`, matchGroupID, tenantID), &g)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrMatchGroupNotFound
		}
		if err != nil {
			return err
		}
		return loadMatchGroupItems(ctx, tx, &g)
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return &g, nil
}

// ListMatchGroups returns every group (any status, newest first) that holds
// the given statement line, journal or canonical transaction: a line's or a
// counterpart's whole match history.
func (s *PgStore) ListMatchGroups(ctx context.Context, tenantID string, f domain.MatchGroupFilter) ([]domain.MatchGroup, error) {
	var q string
	var arg string
	switch {
	case f.StatementLineID != "" && f.JournalID == "" && f.TransactionID == "":
		q, arg = `SELECT match_group_id FROM bank_match_group_bank_items WHERE tenant_id = $1 AND statement_line_id::text = $2`, f.StatementLineID
	case f.JournalID != "" && f.StatementLineID == "" && f.TransactionID == "":
		q, arg = `SELECT match_group_id FROM bank_match_group_book_items WHERE tenant_id = $1 AND ref_type = 'JOURNAL' AND ref_id = $2`, strings.ToLower(f.JournalID)
	case f.TransactionID != "" && f.StatementLineID == "" && f.JournalID == "":
		q, arg = `SELECT match_group_id FROM bank_match_group_book_items WHERE tenant_id = $1 AND ref_type = 'CANONICAL_TXN' AND ref_id = $2`, f.TransactionID
	default:
		return nil, domain.ErrInvalidMatchGroupFilter
	}
	out := []domain.MatchGroup{}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+matchGroupColumns+` FROM bank_match_groups
			WHERE tenant_id = $1 AND match_group_id IN (`+q+`) ORDER BY created_at DESC, match_group_id`, tenantID, arg)
		if err != nil {
			return err
		}
		for rows.Next() {
			var g domain.MatchGroup
			if err := scanMatchGroup(rows, &g); err != nil {
				rows.Close()
				return err
			}
			out = append(out, g)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range out {
			if err := loadMatchGroupItems(ctx, tx, &out[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}
