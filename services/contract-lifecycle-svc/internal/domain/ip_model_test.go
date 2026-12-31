package domain

import (
	"errors"
	"testing"
)

func TestPriority_ValidateNeedsAllFactsAndNoFutureDate(t *testing.T) {
	ok := RecordIPPriorityRequest{PriorityDate: "2025-01-10", PriorityCountry: "gb", PriorityApplicationNo: " GB123 ", EvidenceRef: "doc-1"}
	if err := ok.Validate("2026-01-01"); err != nil || ok.PriorityCountry != "GB" || ok.PriorityApplicationNo != "GB123" {
		t.Fatalf("valid: %v %+v", err, ok)
	}
	for name, mod := range map[string]func(*RecordIPPriorityRequest){
		"future date":    func(r *RecordIPPriorityRequest) { r.PriorityDate = "2027-01-01" },
		"bad date":       func(r *RecordIPPriorityRequest) { r.PriorityDate = "10/01/2025" },
		"bad country":    func(r *RecordIPPriorityRequest) { r.PriorityCountry = "GBR" },
		"no application": func(r *RecordIPPriorityRequest) { r.PriorityApplicationNo = " " },
	} {
		r := RecordIPPriorityRequest{PriorityDate: "2025-01-10", PriorityCountry: "GB", PriorityApplicationNo: "A", EvidenceRef: "d"}
		mod(&r)
		if r.Validate("2026-01-01") == nil {
			t.Errorf("%s accepted", name)
		}
	}
	noDoc := RecordIPPriorityRequest{PriorityDate: "2025-01-10", PriorityCountry: "GB", PriorityApplicationNo: "A"}
	if err := noDoc.Validate("2026-01-01"); !errors.Is(err, ErrIPFactEvidenceRequired) {
		t.Errorf("no evidence: %v", err)
	}
	if PriorityApplies("COPYRIGHT") || !PriorityApplies("PATENT") {
		t.Error("priority applies to patents, trademarks and designs only")
	}
}

func TestOwnership_ValidateAndHistoryEnds(t *testing.T) {
	r := RecordIPOwnershipRequest{OwnerName: "Acme", Basis: "ASSIGNMENT", EffectiveFrom: "2025-05-01", EvidenceRef: "deed"}
	if err := r.Validate("2026-01-01"); err == nil {
		t.Error("an assignment without its instrument was accepted")
	}
	r.ContractID = "c-1"
	if err := r.Validate("2026-01-01"); err != nil {
		t.Errorf("valid assignment: %v", err)
	}
	r.EffectiveFrom = "2026-02-01"
	if err := r.Validate("2026-01-01"); err == nil {
		t.Error("a future ownership change was accepted")
	}
	r2 := RecordIPOwnershipRequest{OwnerName: "x", Basis: "MERGER", EffectiveFrom: "2025-01-01"}
	if err := r2.Validate("2026-01-01"); !errors.Is(err, ErrIPFactEvidenceRequired) {
		t.Errorf("no evidence: %v", err)
	}
	list := WithOwnershipEnds([]IPOwnership{{OwnerName: "A", EffectiveFrom: "2020-01-01"}, {OwnerName: "B", EffectiveFrom: "2024-03-01"}})
	if list[0].EffectiveTo != "2024-02-29" || list[0].Current || !list[1].Current || list[1].EffectiveTo != "" {
		t.Errorf("history ends: %+v", list)
	}
	a := &IPAsset{LegalEntityID: "le-1"}
	if c := CurrentOwner(a, nil); c.Source != "LEGAL_ENTITY_DEFAULT" || c.OwnerName != "le-1" {
		t.Errorf("no history: %+v", c)
	}
	if c := CurrentOwner(a, list); c.Source != "OWNERSHIP_HISTORY" || c.OwnerName != "B" || c.Since != "2024-03-01" {
		t.Errorf("with history: %+v", c)
	}
}

func TestClass_SchemeMustFitTheRightAndTheCodeItsForm(t *testing.T) {
	cases := []struct {
		scheme, code string
		typ          IPType
		ok           bool
	}{
		{"nice", "9", "TRADEMARK", true}, {"NICE", "45", "TRADEMARK", true}, {"NICE", "46", "TRADEMARK", false},
		{"NICE", "09", "TRADEMARK", false}, {"NICE", "9", "PATENT", false},
		{"LOCARNO", "02-01", "DESIGN", true}, {"LOCARNO", "33", "DESIGN", false}, {"LOCARNO", "2", "TRADEMARK", false},
		{"IPC", "G06F 17/30", "PATENT", true}, {"CPC", "g06f", "PATENT", true}, {"IPC", "Z99", "PATENT", false},
		{"OTHER", "custom", "COPYRIGHT", true}, {"XYZ", "1", "TRADEMARK", false},
	}
	for _, c := range cases {
		r := AddIPClassRequest{Scheme: c.scheme, ClassCode: c.code, Description: "goods"}
		if err := r.Validate(c.typ); (err == nil) != c.ok {
			t.Errorf("%s %q on %s: err=%v want ok=%v", c.scheme, c.code, c.typ, err, c.ok)
		}
	}
	if (&AddIPClassRequest{Scheme: "NICE", ClassCode: "9"}).Validate("TRADEMARK") == nil {
		t.Error("a class with no specification was accepted")
	}
}

func TestTerritory_ValidationAndTransitions(t *testing.T) {
	add := AddIPTerritoryRequest{Territory: "gb"}
	if err := add.Validate("2026-01-01"); err != nil || add.Territory != "GB" || add.Status != "CLAIMED" {
		t.Fatalf("claimed: %v %+v", err, add)
	}
	granted := AddIPTerritoryRequest{Territory: "EU", Status: "GRANTED", ReferenceNo: "R1"}
	if err := granted.Validate("2026-01-01"); !errors.Is(err, ErrIPFactEvidenceRequired) {
		t.Errorf("granted without evidence: %v", err)
	}
	granted.EvidenceRef = "cert"
	if err := granted.Validate("2026-01-01"); err != nil || granted.StatusOn != "2026-01-01" {
		t.Errorf("granted: %v %+v", err, granted)
	}
	if (&AddIPTerritoryRequest{Territory: "GB", Status: "REFUSED"}).Validate("2026-01-01") == nil {
		t.Error("a territory cannot be added as REFUSED")
	}
	if (&AddIPTerritoryRequest{Territory: "GBR"}).Validate("2026-01-01") == nil {
		t.Error("a three-letter territory was accepted")
	}
	if (&RecordIPTerritoryStatusRequest{Status: "CLAIMED", EvidenceRef: "d"}).Validate("2026-01-01") == nil {
		t.Error("CLAIMED is not a status to move to")
	}
	if (&RecordIPTerritoryStatusRequest{Status: "FILED", EvidenceRef: "d"}).Validate("2026-01-01") == nil {
		t.Error("FILED without a reference was accepted")
	}
	for _, c := range []struct {
		from, to string
		ok       bool
	}{{"CLAIMED", "FILED", true}, {"FILED", "GRANTED", true}, {"FILED", "REFUSED", true}, {"GRANTED", "LAPSED", true},
		{"CLAIMED", "GRANTED", false}, {"GRANTED", "FILED", false}, {"REFUSED", "GRANTED", false}} {
		if CanMoveTerritory(c.from, c.to) != c.ok {
			t.Errorf("%s -> %s allowed=%v, want %v", c.from, c.to, !c.ok, c.ok)
		}
	}
}

func TestEncumbrance_ValidateAndRelease(t *testing.T) {
	r := AddIPEncumbranceRequest{Kind: "pledge", HolderName: " Bank ", GrantedOn: "2025-01-01", EvidenceRef: "deed"}
	if err := r.Validate("2026-01-01"); err != nil || r.Kind != "PLEDGE" || r.HolderName != "Bank" {
		t.Fatalf("valid: %v %+v", err, r)
	}
	for name, mod := range map[string]func(*AddIPEncumbranceRequest){
		"unknown kind": func(r *AddIPEncumbranceRequest) { r.Kind = "HOPE" },
		"no holder":    func(r *AddIPEncumbranceRequest) { r.HolderName = "" },
		"future":       func(r *AddIPEncumbranceRequest) { r.GrantedOn = "2027-01-01" },
	} {
		x := AddIPEncumbranceRequest{Kind: "LIEN", HolderName: "H", GrantedOn: "2025-01-01", EvidenceRef: "d"}
		mod(&x)
		if x.Validate("2026-01-01") == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := (&AddIPEncumbranceRequest{Kind: "LIEN", HolderName: "H", GrantedOn: "2025-01-01"}).Validate("2026-01-01"); !errors.Is(err, ErrIPFactEvidenceRequired) {
		t.Errorf("no evidence: %v", err)
	}
	rel := ReleaseIPEncumbranceRequest{Reason: "repaid", EvidenceRef: "release-deed"}
	if err := rel.Validate("2026-01-01"); err != nil || rel.ReleasedOn != "2026-01-01" {
		t.Errorf("release: %v %+v", err, rel)
	}
	if (&ReleaseIPEncumbranceRequest{EvidenceRef: "d"}).Validate("2026-01-01") == nil {
		t.Error("a release with no reason was accepted")
	}
}
