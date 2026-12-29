package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// GetBalanceProof evaluates the balance proof for a run as it stands now, the
// same computation CertifyRun applies (BR-02b). Read-only.
func (s *PgStore) GetBalanceProof(ctx context.Context, tenantID, runID string) (*domain.BalanceProof, error) {
	var proof *domain.BalanceProof
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var run domain.ReconciliationRun
		if err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2`,
			runID, tenantID), &run); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRunNotFound
			}
			return err
		}
		if run.PopulationID == nil {
			proof = &domain.BalanceProof{RunID: runID, Result: domain.BalanceNotEvaluated,
				Reason: domain.BalanceReasonPopulationNotFrozen, OpenReconcilingItemIDs: []string{}}
			return nil
		}
		p, err := computeBalanceProof(ctx, tx, tenantID, &run)
		proof = p
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return proof, nil
}

// computeBalanceProof is ZS-CONTROL-001 §14 for one frozen run, in the
// statement's currency:
//
//	unexplained = statement closing balance - book cash balance + Σ open approved reconciling items
//
// The statement balances and the book balance are the ones frozen with the
// population (append-only evidence), never re-read. The open reconciling items
// are read now, because approving and clearing them is what explains the
// difference: every item on the run's bank account, booked on or before the
// statement date, that is
//   - APPROVED (PENDING items explain nothing until a second person approves),
//     unless this run's own certified-to-be matches show its journal reached
//     the bank (it is then in the closing balance, and certifying clears it);
//   - or CLEARED by a run for a LATER statement date (it was still open on
//     this date; this covers certifying an older day after a newer one);
//
// and was declared on the run itself, or on a CERTIFIED run for an earlier statement date (CTO directive D2.2: a
// reperformed run re-declares its items, and a running or superseded origin is not an authoritative input; counting
// the replaced run's too would explain the same difference twice). Unmatched bank lines explain nothing: §14 routes
// unknown transactions through accounting, after which they are in the book
// balance.
func computeBalanceProof(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.ReconciliationRun) (*domain.BalanceProof, error) {
	proof := &domain.BalanceProof{RunID: run.RunID, OpenReconcilingItemIDs: []string{}}

	var currency, opening, closing, bookBalances, bookWM *string
	if err := tx.QueryRow(ctx, `
		SELECT statement_currency, statement_opening_balance::text, statement_closing_balance::text,
		       book_balances::text, book_balance_watermark
		FROM reconciliation_populations
		WHERE population_id = $1 AND tenant_id = $2::uuid
	`, *run.PopulationID, tenantID).Scan(&currency, &opening, &closing, &bookBalances, &bookWM); err != nil {
		return nil, err
	}
	if closing == nil || currency == nil || bookBalances == nil {
		// Legacy register populations, and BNK-03 populations frozen before
		// BR-02b, carry no statement balances: the assertion can't be tested.
		proof.Result, proof.Reason = domain.BalanceIndeterminate, domain.BalanceReasonNoStatementBalances
		return proof, nil
	}
	proof.Currency = *currency
	proof.BookBalanceWatermark = *bookWM
	parse := func(what, v string) (exact.Decimal, error) {
		d, err := exact.Parse(v)
		if err != nil {
			return "", fmt.Errorf("balance proof: frozen %s %q: %w", what, v, err)
		}
		return d, nil
	}
	op, err := parse("opening balance", *opening)
	if err != nil {
		return nil, err
	}
	cl, err := parse("closing balance", *closing)
	if err != nil {
		return nil, err
	}
	proof.StatementOpeningBalance, proof.StatementClosingBalance = &op, &cl

	var balances map[string]string
	if err := json.Unmarshal([]byte(*bookBalances), &balances); err != nil {
		return nil, fmt.Errorf("balance proof: frozen book balances: %w", err)
	}
	var book exact.Decimal // no posting in the statement currency: zero
	for cur, v := range balances {
		d, err := parse("book balance", v)
		if err != nil {
			return nil, err
		}
		if cur == proof.Currency {
			book = d
			continue
		}
		if d.Sign() != 0 {
			if proof.OtherBookBalances == nil {
				proof.OtherBookBalances = map[string]string{}
			}
			proof.OtherBookBalances[cur] = d.String()
		}
	}
	proof.BookBalance = &book
	if len(proof.OtherBookBalances) > 0 {
		// Cash in another currency on the same GL account can't be compared
		// with this statement without an FX basis (the same rule as the
		// unresolved exposure check): never assume it away.
		proof.Result, proof.Reason = domain.BalanceIndeterminate, domain.BalanceReasonBookOtherCurrency
		return proof, nil
	}

	rows, err := tx.Query(ctx, matchedJournalsCTE+`
		SELECT ri.reconciling_item_id::text, ri.amount::text, ri.currency, ri.status, ri.population_id::text, ri.run_id::text,
		       ri.journal_id, ri.decided_seq, ri.cleared_seq, ri.cleared_by_run_id::text,
		       oc.certificate_id::text, om.manifest_sha256
		FROM reconciling_items ri
		JOIN reconciliation_runs dr ON dr.run_id = ri.run_id AND dr.tenant_id = ri.tenant_id
		LEFT JOIN reconciliation_runs cr ON cr.run_id = ri.cleared_by_run_id AND cr.tenant_id = ri.tenant_id
		LEFT JOIN reconciliation_certificates oc ON oc.run_id = ri.run_id AND oc.tenant_id = ri.tenant_id
		LEFT JOIN reconciliation_certificate_manifests om ON om.certificate_id = oc.certificate_id AND om.tenant_id = oc.tenant_id
		WHERE ri.tenant_id = $2::uuid AND ri.bank_account_id = $3::uuid
		  AND ri.transaction_date <= $4::date
		  -- CTO directive D2.2: an item is carried forward only from a CERTIFIED run for an EARLIER statement date
		  -- (the as-issued predecessor snapshot); a running, draft, superseded or failed origin is never an input,
		  -- and a later declaration can never change an earlier day's proof. Items of the run being proved always count.
		  AND (ri.population_id = $1::uuid OR (dr.status = 'CERTIFIED' AND dr.statement_date < $4::date))
		  AND (ri.status = 'APPROVED' OR (ri.status = 'CLEARED' AND cr.statement_date > $4::date))
		  AND NOT (ri.population_id <> $1::uuid AND ri.journal_id IN (SELECT journal_id FROM matched_journals))
		ORDER BY ri.reconciling_item_id
	`, *run.PopulationID, tenantID, run.BankAccountID, run.StatementDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := new(big.Rat)
	otherCurrency := false
	for rows.Next() {
		var id, amount, cur string
		var it domain.BalanceProofItem
		if err := rows.Scan(&id, &amount, &cur, &it.Status, &it.DeclaredInPopulationID, &it.DeclaredByRunID,
			&it.JournalID, &it.DecidedSeq, &it.ClearedSeq, &it.ClearedByRunID, &it.OriginCertificateID, &it.OriginManifestSHA256); err != nil {
			return nil, err
		}
		it.ID, it.Amount, it.Currency = id, amount, cur
		d, err := parse("reconciling item amount", amount)
		if err != nil {
			return nil, err
		}
		if cur != proof.Currency {
			otherCurrency = true
		}
		items.Add(items, d.Rat())
		proof.OpenReconcilingItemIDs = append(proof.OpenReconcilingItemIDs, id)
		proof.OpenItems = append(proof.OpenItems, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Strings(proof.OpenReconcilingItemIDs)
	proof.OpenReconcilingItemCount = len(proof.OpenReconcilingItemIDs)
	if otherCurrency {
		proof.Result, proof.Reason = domain.BalanceIndeterminate, domain.BalanceReasonItemOtherCurrency
		return proof, nil
	}
	if proof.OpenReconcilingItemAmount, err = exact.FromRat(items); err != nil {
		return nil, fmt.Errorf("balance proof: open reconciling items: %w", err)
	}

	diff := new(big.Rat).Sub(cl.Rat(), book.Rat())
	diff.Add(diff, items)
	unexplained, err := exact.FromRat(diff)
	if err != nil {
		return nil, fmt.Errorf("balance proof: difference: %w", err)
	}
	proof.UnexplainedDifference = &unexplained
	switch {
	case diff.Sign() != 0:
		proof.Result, proof.Reason = domain.BalanceFail, domain.BalanceReasonUnexplainedDifference
	case proof.OpenReconcilingItemCount > 0:
		proof.Result = domain.BalancePassWithApprovedExceptions
	default:
		proof.Result = domain.BalancePass
	}
	return proof, nil
}

// balanceProofError is the refusal CertifyRun returns for a proof that can't
// certify, with the figures so the caller can see why.
func balanceProofError(p *domain.BalanceProof) error {
	if p.Result == domain.BalanceFail {
		return fmt.Errorf("%w: closing %s %s, book %s, open approved reconciling items %s (%d), unexplained %s",
			domain.ErrBalanceUnexplainedDifference, p.Currency, p.StatementClosingBalance, p.BookBalance,
			p.OpenReconcilingItemAmount, p.OpenReconcilingItemCount, p.UnexplainedDifference)
	}
	return fmt.Errorf("%w (%s)", domain.ErrBalanceNotProven, p.Reason)
}

// certBalanceColumns / certBalanceTargets read a certificate's balance proof
// (all NULL on certificates issued before BR-02b).
const certBalanceColumns = `balance_result, balance_currency, statement_closing_balance::text, book_balance::text,
	open_reconciling_item_count, open_reconciling_item_amount::text, unexplained_difference::text`

func certBalanceTargets(c *domain.ReconciliationCertificate) []any {
	return []any{&c.BalanceResult, &c.BalanceCurrency, &c.StatementClosingBalance, &c.BookBalance,
		&c.OpenReconcilingItemCount, &c.OpenReconcilingItemAmount, &c.UnexplainedDifference}
}
