package domain

// AccountBalancesQuery scopes one page of the read-only account-balances
// control population (BR-02b): for each requested account and currency, the
// sum of every posted ledger entry dated on or before AsOf, signed by
// NormalBalance. It is an account's balance at a cut-off, the BOOK-side figure
// bank-reconciliation-svc's balance proof compares with a bank statement's
// closing balance (ZS-CONTROL-001 §14 "Statement closing balance = book cash
// balance +/- approved reconciling items").
type AccountBalancesQuery struct {
	LegalEntityID string
	AccountCodes  []string
	NormalBalance string // DEBIT: debit - credit; CREDIT: credit - debit
	AsOf          string // YYYY-MM-DD, inclusive
	Limit         int
	// AfterRecordID is the last "<account_code>:<currency>" record_id of the
	// previous page. Empty for the first page.
	AfterRecordID string
}
