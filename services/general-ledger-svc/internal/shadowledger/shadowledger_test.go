package shadowledger

import (
	"errors"
	"math/big"
	"testing"
)

func zero() *big.Rat { return new(big.Rat) }

func TestEquivalentWhenEveryAccountAgrees(t *testing.T) {
	legacy := []LegacyLine{
		{"1000-CASH", "1000", "150.10"},
		{"1010-PETTY", "1000", "-0.10"}, // two legacy accounts into one ZoikoSuite account
		{"4000-SALES", "4000", "-150.00"},
	}
	zoiko := []ZoikoLine{{"1000", "150.00"}, {"4000", "-150.00"}}
	if err := Validate(legacy); err != nil {
		t.Fatal(err)
	}
	r := Compare(legacy, zoiko, zero())
	if r.Verdict != Equivalent || r.MatchedCount != 2 || len(r.Rows) != 2 {
		t.Fatalf("%+v", r)
	}
	if r.Rows[0].LegacyNet != "150.00" || len(r.Rows[0].LegacyAccounts) != 2 || r.Rows[0].Difference != "0.00" {
		t.Fatalf("legacy accounts are summed per ZoikoSuite account: %+v", r.Rows[0])
	}
	if r.LegacyTotalDebit != "150.00" || r.LegacyTotalCredit != "150.00" || r.ZoikoTotalDebit != "150.00" {
		t.Fatalf("totals %+v", r)
	}
}

func TestDifferencesAndMissingAccounts(t *testing.T) {
	legacy := []LegacyLine{
		{"1000", "1000", "100.005"}, // a third decimal is compared exactly, not rounded away
		{"2000", "2000", "50.00"},   // ZoikoSuite has no such account
		{"4000", "4000", "-150.005"},
	}
	zoiko := []ZoikoLine{{"1000", "100.00"}, {"4000", "-150.005"}, {"3000", "0.01"}}
	r := Compare(legacy, zoiko, zero())
	status := map[string]Row{}
	for _, row := range r.Rows {
		status[row.AccountCode] = row
	}
	if r.Verdict != NotEquivalent || status["1000"].Status != Different || status["1000"].Difference != "0.005" ||
		status["2000"].Status != OnlyLegacy || status["3000"].Status != OnlyZoiko || status["4000"].Status != Matched {
		t.Fatalf("%+v", r)
	}
	if r.DifferentCount != 1 || r.OnlyLegacyCount != 1 || r.OnlyZoikoCount != 1 || r.MatchedCount != 1 {
		t.Fatalf("counts %+v", r)
	}
}

func TestToleranceIsExplicitAndAbsolute(t *testing.T) {
	legacy := []LegacyLine{{"1000", "1000", "100.01"}, {"4000", "4000", "-100.01"}}
	zoiko := []ZoikoLine{{"1000", "100.00"}, {"4000", "-100.00"}}
	if Compare(legacy, zoiko, zero()).Verdict != NotEquivalent {
		t.Fatal("zero tolerance means exact")
	}
	if Compare(legacy, zoiko, big.NewRat(1, 100)).Verdict != Equivalent {
		t.Fatal("a stated tolerance of 0.01 accepts a 0.01 difference")
	}
	// a zero-balance account listed by one side only is not a difference
	legacy = append(legacy, LegacyLine{"9999-UNUSED", "9999", "0"})
	if r := Compare(legacy, zoiko, big.NewRat(1, 100)); r.Verdict != Equivalent {
		t.Fatalf("%+v", r)
	}
}

func TestInvalidExtractsAreRefused(t *testing.T) {
	for name, lines := range map[string][]LegacyLine{
		"empty":            nil,
		"unbalanced":       {{"1000", "1000", "10"}, {"4000", "4000", "-9.99"}},
		"no mapping":       {{"1000", "", "10"}, {"4000", "4000", "-10"}},
		"exponent":         {{"1000", "1000", "1e3"}, {"4000", "4000", "-1000"}},
		"13 decimals":      {{"1000", "1000", "0.0000000000001"}, {"4000", "4000", "-0.0000000000001"}},
		"duplicate legacy": {{"1000", "1000", "10"}, {"1000", "4000", "-10"}},
	} {
		if err := Validate(lines); !errors.Is(err, ErrInvalidExtract) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHashesAreCanonical(t *testing.T) {
	a := []LegacyLine{{"1000", "1000", "10"}, {"4000", "4000", "-10.00"}}
	b := []LegacyLine{{"4000", "4000", "-10"}, {"1000", "1000", "10.00"}}
	if LinesHash(a) != LinesHash(b) {
		t.Fatal("order and trailing zeros do not change the lines hash")
	}
	r := Compare(a, []ZoikoLine{{"1000", "10.00"}, {"4000", "-10.00"}}, zero())
	h1 := ReportHash("tb", "x", LinesHash(a), "0", r)
	r.Rows[0].ZoikoNet = "10.01"
	if ReportHash("tb", "x", LinesHash(a), "0", r) == h1 {
		t.Fatal("the report hash covers every row")
	}
}
