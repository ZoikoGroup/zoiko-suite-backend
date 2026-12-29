package domain

import "zoiko.io/bank-reconciliation-svc/internal/exact"

// BookBalance is the GL cash account's balance at a statement date (BR-02b),
// read from general-ledger-svc's account-balances population: the exact sum of
// every posting dated on or before AsOf, per currency. No posting at all is an
// empty Balances map (a zero balance in every currency).
type BookBalance struct {
	AccountCode string
	AsOf        string // YYYY-MM-DD
	Balances    map[string]exact.Decimal
	Watermark   string
	Source      string
}
