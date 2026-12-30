package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// TR-17 (treasury A31): FX exposure counts foreign-currency bank balances,
// records a hash of the source population it was calculated from, and
// returns its buckets in a fixed order. ZS-SVC-E-001 BNK-10 required inputs:
// "foreign-currency bank balances; AR/AP/open financial items; ..."; evidence:
// "Source population hashes".

const (
	// FXCategoryBankBalance is the bucket category of the entity's balances
	// held in the exposure currency.
	FXCategoryBankBalance = "BANK_BALANCE"
	// FXBucketCurrent holds balances: cash held now, not a flow that falls
	// due in a maturity window.
	FXBucketCurrent = "CURRENT"
	// FXSourcePopulationHashVersion prefixes the hash so its line format can
	// change without a stored hash being misread.
	FXSourcePopulationHashVersion = "v1:"
)

// FXMaturityBuckets is the fixed order buckets are returned and stored in.
var FXMaturityBuckets = []string{FXBucketCurrent, "0-30D", "31-90D", "91-180D", "181-365D", "365D+"}

// FXBankBalanceRef is one bank balance an exposure counted: which account,
// which balance record, the amount and when the bank reported it.
type FXBankBalanceRef struct {
	BankAccountID string    `json:"bank_account_id"`
	BalanceID     string    `json:"balance_id"`
	Amount        Decimal   `json:"amount"`
	AsOfTimestamp time.Time `json:"as_of_timestamp"`
}

// FXSourcePopulation is everything an exposure was composed from.
type FXSourcePopulation struct {
	Inflows, Outflows []ExpectedCashFlow
	BankBalances      []FXBankBalanceRef
	// MissingBankBalances lists ACTIVE accounts in the exposure currency
	// with no balance on file: the population is incomplete.
	MissingBankBalances []string
}

// SortFXBuckets orders buckets by FXMaturityBuckets, then category, so the
// stored JSON is the same for the same figures.
func SortFXBuckets(buckets []FXExposureBucket) {
	rank := map[string]int{}
	for i, b := range FXMaturityBuckets {
		rank[b] = i
	}
	sort.SliceStable(buckets, func(i, j int) bool {
		ri, iok := rank[buckets[i].MaturityBucket]
		rj, jok := rank[buckets[j].MaturityBucket]
		if !iok {
			ri = len(FXMaturityBuckets)
		}
		if !jok {
			rj = len(FXMaturityBuckets)
		}
		if ri != rj {
			return ri < rj
		}
		if buckets[i].MaturityBucket != buckets[j].MaturityBucket {
			return buckets[i].MaturityBucket < buckets[j].MaturityBucket
		}
		return buckets[i].Category < buckets[j].Category
	})
}

// Hash is the population's source hash and its item count. Each item is one
// canonical line (direction, category or account and balance record, UTC
// time, exact amount), the lines sorted, so the hash depends on the items
// and not on the order sources returned them. An account with no balance
// is a line too: a population missing one is not the same population.
func (p FXSourcePopulation) Hash() (string, int, error) {
	var lines []string
	flow := func(dir string, f ExpectedCashFlow) error {
		amt, err := canonicalFXAmount(f.Amount)
		if err != nil {
			return err
		}
		lines = append(lines, fmt.Sprintf("flow|%s|%s|%s|%s", dir, f.Category, f.DueDate.UTC().Format(time.RFC3339Nano), amt))
		return nil
	}
	for _, f := range p.Inflows {
		if err := flow("in", f); err != nil {
			return "", 0, err
		}
	}
	for _, f := range p.Outflows {
		if err := flow("out", f); err != nil {
			return "", 0, err
		}
	}
	for _, b := range p.BankBalances {
		amt, err := canonicalFXAmount(b.Amount)
		if err != nil {
			return "", 0, err
		}
		lines = append(lines, fmt.Sprintf("balance|%s|%s|%s|%s", b.BankAccountID, b.BalanceID, b.AsOfTimestamp.UTC().Format(time.RFC3339Nano), amt))
	}
	for _, id := range p.MissingBankBalances {
		lines = append(lines, "balance-missing|"+id)
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return FXSourcePopulationHashVersion + hex.EncodeToString(sum[:]), len(lines), nil
}

// canonicalFXAmount renders an amount by value: 10, 10.0 and 10.0000 are
// the same line.
func canonicalFXAmount(d Decimal) (string, error) {
	r, err := d.Rat()
	if err != nil {
		return "", err
	}
	return CanonicalAmount(new(big.Rat).Set(r)), nil
}
