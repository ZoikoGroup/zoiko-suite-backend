package store

import (
	"context"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// accountBalancesScope is the account-balances population (BR-02b): one row
// per requested account and currency, summing EVERY posted ledger entry dated
// on or before the cut-off, across fiscal periods (a balance, not a period's
// movement). Reversed journals' entries and their reversals are both included,
// as the ledger holds them; they net to zero. It reads ledger_entries, the
// authoritative store, never the ledger_balances projection.
//
// $1 tenant_id, $2 legal_entity_id, $3 account codes, $4 normal balance, $5
// as_of (inclusive).
const accountBalancesScope = `
	SELECT (le.account_code || ':' || le.currency_code)  AS record_id,
	       le.account_code                               AS reference,
	       SUM(CASE WHEN $4::text = 'DEBIT' THEN le.debit_amount - le.credit_amount
	                ELSE le.credit_amount - le.debit_amount END) AS amount,
	       le.currency_code                              AS currency,
	       MAX(le.transaction_date)                      AS txn_date,
	       MAX(le.entry_seq)                             AS max_seq,
	       jsonb_build_object(
	           'account_code',  le.account_code,
	           'as_of',         $5::text,
	           'entry_count',   COUNT(*)::text,
	           'max_entry_seq', MAX(le.entry_seq)::text) AS attrs,
	       COUNT(*)                                      AS entry_count
	FROM ledger_entries le
	WHERE le.tenant_id = $1::uuid
	  AND le.legal_entity_id = $2::uuid
	  AND le.account_code = ANY($3::text[])
	  AND le.transaction_date <= $5::date
	GROUP BY le.account_code, le.currency_code`

// QueryAccountBalancesPopulation returns one keyset page of the
// account-balances population with the whole-set watermark and declared
// totals, all from ONE REPEATABLE READ read-only transaction. The watermark
// digest covers each record's amount, entry count and max entry_seq, so any
// new posting dated on or before the cut-off moves it, even one that nets to
// zero with its reversal.
func (s *PgStore) QueryAccountBalancesPopulation(ctx context.Context, tenantID string, q domain.AccountBalancesQuery) (*domain.ControlPopulationPage, error) {
	return s.queryGroupedPopulation(ctx, tenantID, groupedPopulationSpec{
		scope:      accountBalancesScope,
		scopeArgs:  []any{tenantID, q.LegalEntityID, q.AccountCodes, q.NormalBalance, q.AsOf},
		digestExpr: `record_id || '|' || amount::text || '|' || currency || '|' || entry_count::text || '|' || max_seq::text`,
		wmPrefix:   "gl13",
		after:      q.AfterRecordID,
		limit:      q.Limit,
	})
}
