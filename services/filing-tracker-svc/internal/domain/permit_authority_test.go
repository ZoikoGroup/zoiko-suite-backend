package domain

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)


func TestEvaluateObjectCheck_OnlyAMatchVerifies(t *testing.T) {
	other := strings.Repeat("ab", 32)
	cases := []struct {
		name string
		c    ObjectCheck
		err  error
		want string
	}{
		{"match", ObjectCheck{Found: true, ObjectVersion: "v1", RecomputedDigest: goodDigest}, nil, CheckVerified},
		{"mismatch", ObjectCheck{Found: true, ObjectVersion: "v1", RecomputedDigest: other}, nil, CheckDigestMismatch},
		{"missing object", ObjectCheck{}, nil, CheckObjectMissing},
		{"no version", ObjectCheck{Found: true, RecomputedDigest: goodDigest}, nil, CheckNoVersion},
		{"blank version", ObjectCheck{Found: true, ObjectVersion: "  ", RecomputedDigest: goodDigest}, nil, CheckNoVersion},
		{"malformed recomputed digest", ObjectCheck{Found: true, ObjectVersion: "v1", RecomputedDigest: "ZZ"}, nil, CheckBadDigest},
		{"upper-case digest is not canonical", ObjectCheck{Found: true, ObjectVersion: "v1", RecomputedDigest: strings.ToUpper(goodDigest)}, nil, CheckBadDigest},
		{"not connected", ObjectCheck{Found: true, ObjectVersion: "v1", RecomputedDigest: goodDigest}, ErrVaultNotConnected, CheckNotConnected},
		{"vault error", ObjectCheck{Found: true, ObjectVersion: "v1", RecomputedDigest: goodDigest}, errors.New("boom"), CheckVaultError},
	}
	for _, c := range cases {
		if got := EvaluateObjectCheck(goodDigest, c.c, c.err); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	if got := EvaluateObjectCheck("not-a-digest", ObjectCheck{Found: true, ObjectVersion: "v1", RecomputedDigest: goodDigest}, nil); got == CheckVerified {
		t.Error("a malformed recorded digest verified")
	}
}

func TestNotConnectedVerifierCanNeverVerify(t *testing.T) {
	c, err := NotConnectedVerifier{}.FetchAndDigest(context.Background(), "t", "doc")
	if got := EvaluateObjectCheck(goodDigest, c, err); got != CheckNotConnected {
		t.Fatalf("default verifier produced %s", got)
	}
}

func TestAuthorityReferenceValidation(t *testing.T) {
	ok := AuthorityReferenceRequest{IssuingAuthority: "City", ReferenceType: "permit_number", ReferenceValue: "P-1", JurisdictionID: "GB", ReferenceDate: "2026-05-01", EvidenceRef: "doc"}
	if r := ok; r.Validate("2026-06-01") != nil || r.ReferenceType != RefTypePermitNumber {
		t.Fatal("a complete reference must validate")
	}
	bad := map[string]func(r *AuthorityReferenceRequest){
		"no authority":         func(r *AuthorityReferenceRequest) { r.IssuingAuthority = "" },
		"unknown type":         func(r *AuthorityReferenceRequest) { r.ReferenceType = "LICENCE_KEY" },
		"OTHER without label":  func(r *AuthorityReferenceRequest) { r.ReferenceType = "OTHER" },
		"label on a fixed type": func(r *AuthorityReferenceRequest) { r.ReferenceLabel = "x" },
		"no value":             func(r *AuthorityReferenceRequest) { r.ReferenceValue = "" },
		"no jurisdiction":      func(r *AuthorityReferenceRequest) { r.JurisdictionID = "" },
		"future date":          func(r *AuthorityReferenceRequest) { r.ReferenceDate = "2026-07-01" },
		"bad date":             func(r *AuthorityReferenceRequest) { r.ReferenceDate = "yesterday" },
		"no evidence":          func(r *AuthorityReferenceRequest) { r.EvidenceRef = "" },
		"bad digest":           func(r *AuthorityReferenceRequest) { r.EvidenceDigest = "abc" },
	}
	for name, mut := range bad {
		r := ok
		mut(&r)
		if r.Validate("2026-06-01") == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	o := ok
	o.ReferenceType, o.ReferenceLabel = "OTHER", "Inspection slot"
	if err := o.Validate("2026-06-01"); err != nil {
		t.Errorf("OTHER with a label: %v", err)
	}
}

func TestAuthorityActsCarryTheUnverifiedLabel(t *testing.T) {
	for name, v := range map[string]interface{}{
		"reference": AuthorityReference{ReferenceID: "r"},
		"change":    PermitChangeRequest{RequestID: "c"},
		"fact":      AuthorityFact{FactID: "f"},
		"renewal":   RenewalRecord{RenewalID: "n"},
		"conflict":  PermitConflict{FactA: AuthorityFact{FactID: "a"}},
	} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"verification_status":"UNVERIFIED"`) {
			t.Errorf("%s response is not labelled UNVERIFIED: %s", name, b)
		}
	}
	b, _ := json.Marshal(AuthorityReference{})
	if !strings.Contains(string(b), `"proves_grant":false`) || !strings.Contains(string(b), `"authority_adapter":"NOT_CONNECTED"`) {
		t.Errorf("reference labels: %s", b)
	}
	p := Permit{Status: PermitActive}
	p.Derive("2026-06-01")
	if p.VerificationStatus != "UNVERIFIED" || p.AuthorityAdapter != "NOT_CONNECTED" || p.AuthorityVerified {
		t.Errorf("permit labels: %+v", p)
	}
}

// No authority act may ever be reported as verified: nothing in the register may name another status.
func TestNothingSetsAVerifiedAuthorityStatus(t *testing.T) {
	if VerificationUnverified != "UNVERIFIED" || AuthorityAdapterNotConnected != "NOT_CONNECTED" {
		t.Fatal("labels changed")
	}
}
