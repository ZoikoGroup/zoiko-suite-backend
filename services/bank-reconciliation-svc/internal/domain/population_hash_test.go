package domain_test

// BR-01: the population hash recipes. The expected digests were computed by an
// independent implementation (Python hashlib over the documented line format,
// "<id>:<source_record_id>|<amount>|<currency>|<status>|<included>\n" in id
// order), not by this Go code, so these tests check the recipe rather than
// compare the code with itself.

import (
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func ptrInt(v int64) *int64 { return &v }

func ptrDec(s string) *exact.Decimal { d := exact.Must(s); return &d }

// Version 1 must keep reproducing hashes recorded before BR-01 from their
// stored amount_cents. Items are given out of order on purpose.
func TestHashPopulationLinesV1_ReproducesPreBR01Recipe(t *testing.T) {
	items := []domain.PopulationLineItem{
		{StatementLineID: "b", SourceRecordID: "b", AmountCents: ptrInt(12345), Currency: "USD", LineStatus: "UNMATCHED", Included: true},
		{StatementLineID: "a", SourceRecordID: "a", AmountCents: ptrInt(-500), Currency: "USD", LineStatus: "MATCHED", Included: true},
	}
	const want = "979469469ea4b63bb40f0249cfccda4e462be5ffe698e2a503c26b5e1bfbc7e6"
	if got := domain.HashPopulationLinesV1(items); got != want {
		t.Fatalf("v1 hash = %s, want %s: hashes recorded before BR-01 could no longer be verified", got, want)
	}
}

// Version 2 hashes the exact canonical amount text.
func TestHashPopulationLines_V2HashesExactCanonicalAmounts(t *testing.T) {
	items := []domain.PopulationLineItem{
		{StatementLineID: "b", SourceRecordID: "b", Amount: ptrDec("123.450"), Currency: "USD", LineStatus: "UNMATCHED", Included: true},
		{StatementLineID: "a", SourceRecordID: "a", Amount: ptrDec("-5.00"), Currency: "USD", LineStatus: "MATCHED", Included: true},
	}
	const want = "fad806930048ea16f4f59b59f72c7e4160768a1f5087092ed67581766e09d9d9"
	if got := domain.HashPopulationLines(items); got != want {
		t.Fatalf("v2 hash = %s, want %s", got, want)
	}
	if domain.PopulationHashVersion != 2 {
		t.Fatalf("PopulationHashVersion = %d; the recipe above is version 2", domain.PopulationHashVersion)
	}
}

// The defect the v2 recipe exists to fix: two populations that differ only in
// a 3-decimal currency's last digit must not hash the same.
func TestHashPopulationLines_V2DistinguishesThirdDecimal(t *testing.T) {
	line := func(amount string) []domain.PopulationLineItem {
		return []domain.PopulationLineItem{{StatementLineID: "a", SourceRecordID: "a", Amount: ptrDec(amount), Currency: "BHD", LineStatus: "UNMATCHED", Included: true}}
	}
	if domain.HashPopulationLines(line("1.234")) == domain.HashPopulationLines(line("1.231")) {
		t.Fatal("1.234 and 1.231 BHD produced the same population hash")
	}
}
