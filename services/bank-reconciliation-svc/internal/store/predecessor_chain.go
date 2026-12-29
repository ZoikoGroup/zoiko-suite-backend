package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// checkPredecessorChain is CTO directive D2.2's "require completeness of the required predecessor chain ... do not silently
// skip missing runs", for a run that carries items forward (BR-17f).
//
// The approved reconciliation cadence is not defined anywhere, so this does not guess one. It refuses only what it can SEE:
// between the oldest origin run of a carried item and this run, a day for which this service holds a statement line or a run
// for the same legal entity and bank account, but no CERTIFIED run. Such a day was started or received and never certified,
// so the carry would silently step over it. A day with no statement and no run is invisible without a cadence and is not
// judged here (the remaining gap, for Finance Controls).
//
// It runs only when the option is on and only when something is carried; a run whose proof carries nothing is unaffected.
func (s *PgStore) checkPredecessorChain(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.ReconciliationRun, proof *domain.BalanceProof) error {
	if !s.requirePredecessorChain || run.PopulationID == nil {
		return nil
	}
	var carried []string
	for _, it := range proof.OpenItems {
		if it.DeclaredInPopulationID != *run.PopulationID {
			carried = append(carried, it.ID)
		}
	}
	if len(carried) == 0 {
		return nil
	}
	var origin *string
	if err := tx.QueryRow(ctx, `
		SELECT min(dr.statement_date)::text
		FROM reconciling_items ri
		JOIN reconciliation_runs dr ON dr.run_id = ri.run_id AND dr.tenant_id = ri.tenant_id
		WHERE ri.tenant_id = $1::uuid AND ri.reconciling_item_id = ANY($2::uuid[])`, tenantID, carried).Scan(&origin); err != nil {
		return err
	}
	if origin == nil {
		return nil
	}
	rows, err := tx.Query(ctx, `
		WITH days AS (
			SELECT statement_date AS d FROM statement_lines
			WHERE tenant_id = $1::uuid AND legal_entity_id = $2::uuid AND bank_account_id = $3::uuid
			  AND statement_date > $4::date AND statement_date < $5::date
			UNION
			SELECT statement_date FROM reconciliation_runs
			WHERE tenant_id = $1::uuid AND legal_entity_id = $2::uuid AND bank_account_id = $3::uuid
			  AND statement_date > $4::date AND statement_date < $5::date
		)
		SELECT d::text FROM days
		WHERE NOT EXISTS (SELECT 1 FROM reconciliation_runs r
		                  WHERE r.tenant_id = $1::uuid AND r.legal_entity_id = $2::uuid AND r.bank_account_id = $3::uuid
		                    AND r.statement_date = days.d AND r.status = 'CERTIFIED')
		ORDER BY d LIMIT 11`, tenantID, run.LegalEntityID, run.BankAccountID, *origin, run.StatementDate)
	if err != nil {
		return err
	}
	defer rows.Close()
	var missing []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return err
		}
		missing = append(missing, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	more := ""
	if len(missing) > 10 {
		missing, more = missing[:10], " and more"
	}
	return fmt.Errorf("%w: no certified run for %s%s (items carried from %s)", domain.ErrPredecessorChainIncomplete, strings.Join(missing, ", "), more, *origin)
}
