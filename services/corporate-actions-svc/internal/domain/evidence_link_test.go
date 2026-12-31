package domain

import (
	"strings"
	"testing"
)

func TestSupersedeEvidenceLinkRequest_Validate(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	succ := func() *SuccessorEvidence {
		return &SuccessorEvidence{EvidenceType: "TRANSFER_INSTRUMENT", DocumentRef: " vault://d/2 ", DigestSHA256: strings.ToUpper(digest)}
	}
	ok := SupersedeEvidenceLinkRequest{Disposition: LinkSuperseded, Reason: "wrong instrument attached", EffectiveDate: "2026-03-01", Source: "audit finding 12", Successor: succ()}
	if err := ok.Validate(); err != nil || ok.Successor.DocumentRef != "vault://d/2" || ok.Successor.DigestSHA256 != digest {
		t.Fatalf("valid supersession: %v %+v", err, ok.Successor)
	}
	disputed := SupersedeEvidenceLinkRequest{Disposition: LinkDisputed, Reason: "contested", EffectiveDate: "2026-03-01", Source: "secretary"}
	if err := disputed.Validate(); err != nil {
		t.Fatalf("a dispute needs no successor: %v", err)
	}
	for name, mut := range map[string]func(*SupersedeEvidenceLinkRequest){
		"unknown disposition":         func(r *SupersedeEvidenceLinkRequest) { r.Disposition = "DELETED" },
		"no reason":                   func(r *SupersedeEvidenceLinkRequest) { r.Reason = " " },
		"no source":                   func(r *SupersedeEvidenceLinkRequest) { r.Source = "" },
		"bad date":                    func(r *SupersedeEvidenceLinkRequest) { r.EffectiveDate = "March" },
		"supersede with no successor": func(r *SupersedeEvidenceLinkRequest) { r.Successor = nil },
		"bad successor digest":        func(r *SupersedeEvidenceLinkRequest) { r.Successor.DigestSHA256 = "xyz" },
		"dispute with a successor":    func(r *SupersedeEvidenceLinkRequest) { r.Disposition = LinkDisputed },
	} {
		r := SupersedeEvidenceLinkRequest{Disposition: LinkSuperseded, Reason: "r", EffectiveDate: "2026-03-01", Source: "s", Successor: succ()}
		mut(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s should be refused", name)
		}
	}
}

func TestRestrictEvidenceLinkRequest_Validate(t *testing.T) {
	ok := RestrictEvidenceLinkRequest{RestrictionClass: "PERSONAL_DATA", Reason: "passport scan attached by mistake"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []RestrictEvidenceLinkRequest{{RestrictionClass: "DELETE", Reason: "r"}, {RestrictionClass: "PERSONAL_DATA"}} {
		if err := r.Validate(); err == nil {
			t.Errorf("should be refused: %+v", r)
		}
	}
}
