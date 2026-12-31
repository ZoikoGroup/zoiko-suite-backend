package domain

import "testing"

func f(v float64) *float64 { return &v }

func capTable() CapTable {
	return CapTable{LegalEntityID: "le-1", AsOf: "2026-12-15", Classes: []ClassCapTable{
		{ClassCode: "ORD", VotingRights: true, IssuedQuantity: 1000, Holders: []HolderPosition{{HolderID: "h-big", Quantity: 600}, {HolderID: "h-mid", Quantity: 300}, {HolderID: "h-small", Quantity: 100}}},
		{ClassCode: "PREF", VotingRights: false, IssuedQuantity: 5000, Holders: []HolderPosition{{HolderID: "h-pref", Quantity: 5000}}},
	}}
}

func codes(r BeneficialOwnerReview) map[string]int {
	m := map[string]int{}
	for _, x := range r.Findings {
		m[x.Code]++
	}
	return m
}

func TestReview_FlagsUndeclaredHolderOverThreshold(t *testing.T) {
	r := ReviewBeneficialOwners(capTable(), nil, 25)
	c := codes(r)
	if c[FindingUndeclaredOverThreshold] != 2 {
		t.Fatalf("want h-big and h-mid flagged, got %+v", r.Findings)
	}
	for _, x := range r.Findings {
		if x.HolderID == "h-pref" || x.HolderID == "h-small" {
			t.Fatalf("non-voting or small holder flagged: %+v", x)
		}
	}
	if r.ChainTracing != "NOT_PERFORMED" || r.SanctionsScreening != "NOT_CONNECTED" {
		t.Fatalf("limits must be stated: %+v", r)
	}
}

func TestReview_DeclaredHolderIsNotFlaggedAndMismatchIs(t *testing.T) {
	d := []BeneficialOwner{
		{UboID: "u1", OwnerName: "A", SourceHolderID: "h-big", OwnershipPercentage: f(60), ControlType: ControlShares, Status: BOConfirmed},
		{UboID: "u2", OwnerName: "B", SourceHolderID: "h-mid", OwnershipPercentage: f(45), ControlType: ControlShares, Status: BOConfirmed},
	}
	c := codes(ReviewBeneficialOwners(capTable(), d, 25))
	if c[FindingUndeclaredOverThreshold] != 0 || c[FindingPercentageMismatch] != 1 {
		t.Fatalf("want only a mismatch on h-mid, got %v", c)
	}
}

func TestReview_CeasedDeclarationDoesNotCountAndUnconfirmedIsReported(t *testing.T) {
	d := []BeneficialOwner{
		{UboID: "u1", OwnerName: "A", SourceHolderID: "h-big", OwnershipPercentage: f(60), ControlType: ControlShares, Status: BOCeased},
		{UboID: "u2", OwnerName: "B", SourceHolderID: "h-mid", OwnershipPercentage: f(30), ControlType: ControlShares, Status: BODeclared},
	}
	c := codes(ReviewBeneficialOwners(capTable(), d, 25))
	if c[FindingUndeclaredOverThreshold] != 1 || c[FindingUnconfirmed] != 1 {
		t.Fatalf("ceased h-big must be flagged again and u2 reported unconfirmed, got %v", c)
	}
}

func TestDeclareValidation(t *testing.T) {
	ok := DeclareBeneficialOwnerRequest{LegalEntityID: "le", OwnerType: OwnerPerson, OwnerName: "X", ControlType: ControlShares, OwnershipPercentage: f(30)}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.OwnershipPercentage = nil
	if bad.Validate() == nil {
		t.Fatal("SHARES without a percentage must be refused")
	}
	bad = ok
	bad.OwnershipPercentage = f(101)
	if bad.Validate() == nil {
		t.Fatal("over 100 must be refused")
	}
	bad = ok
	bad.OwnerType = "ROBOT"
	if bad.Validate() == nil {
		t.Fatal("unknown owner type must be refused")
	}
}
