package domain

import (
	"math/big"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// bigRat accumulates exact decimal sums.
type bigRat struct{ r *big.Rat }

func newBigRat() *bigRat { return &bigRat{r: new(big.Rat)} }

func (b *bigRat) add(d exact.Decimal) {
	if d != "" {
		b.r.Add(b.r, d.Rat())
	}
}

func (b *bigRat) zero() bool { return b.r.Sign() == 0 }

func (b *bigRat) decimal() exact.Decimal {
	d, err := exact.FromRat(b.r)
	if err != nil {
		return ""
	}
	return d
}
