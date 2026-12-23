package domain

import (
	"strings"
	"testing"
)

const goodDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestChangeRequestInput_Validate(t *testing.T) {
	ok := func(in ChangeRequestInput) error { return in.Validate("2026-06-01") }
	if err := ok(ChangeRequestInput{Kind: "suspend", Reason: "r", AuthorityAction: "ENTITY_INITIATED"}); err != nil {
		t.Fatalf("entity-initiated suspend needs no evidence: %v", err)
	}
	in := ChangeRequestInput{Kind: "SUSPEND", Reason: "r", AuthorityAction: "ENTITY_INITIATED"}
	_ = in.Validate("2026-06-01")
	if in.Kind != "SUSPEND" || in.EffectiveOn != "2026-06-01" {
		t.Errorf("not normalised: %+v", in)
	}
	for name, bad := range map[string]ChangeRequestInput{
		"authority act without evidence": {Kind: "REVOKE", Reason: "r", AuthorityAction: "AUTHORITY_ORDERED"},
		"variation without evidence":     {Kind: "VARIATION", Reason: "r", AuthorityAction: "ENTITY_INITIATED", Payload: ChangePayload{NewExpiresOn: "2027-01-01"}},
		"correction without evidence":    {Kind: "CORRECTION", Reason: "r", AuthorityAction: "ENTITY_INITIATED", Payload: ChangePayload{PermitNo: "X"}},
		"empty variation":                {Kind: "VARIATION", Reason: "r", AuthorityAction: "ENTITY_INITIATED", EvidenceRef: "e"},
		"empty correction":               {Kind: "CORRECTION", Reason: "r", AuthorityAction: "ENTITY_INITIATED", EvidenceRef: "e"},
		"bad precision":                  {Kind: "CORRECTION", Reason: "r", AuthorityAction: "ENTITY_INITIATED", EvidenceRef: "e", Payload: ChangePayload{ExpiryPrecision: "HOUR"}},
		"unknown kind":                   {Kind: "EXPIRE", Reason: "r", AuthorityAction: "ENTITY_INITIATED"},
		"missing authority_action":       {Kind: "SUSPEND", Reason: "r"},
		"no reason":                      {Kind: "SUSPEND", AuthorityAction: "ENTITY_INITIATED"},
		"malformed digest":               {Kind: "SUSPEND", Reason: "r", AuthorityAction: "ENTITY_INITIATED", EvidenceDigest: "ABC"},
		"bad variation date":             {Kind: "VARIATION", Reason: "r", AuthorityAction: "AUTHORITY_ORDERED", EvidenceRef: "e", Payload: ChangePayload{NewExpiresOn: "31/12/2027"}},
	} {
		if err := ok(bad); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	good := ChangeRequestInput{Kind: "CORRECTION", Reason: "r", AuthorityAction: "AUTHORITY_ORDERED", EvidenceRef: "e", EvidenceDigest: goodDigest, Payload: ChangePayload{ExpiresOn: "2027-01-01"}}
	if err := ok(good); err != nil {
		t.Errorf("valid correction: %v", err)
	}
}

func TestChangeKindStatuses(t *testing.T) {
	allowed := func(kind string, st PermitStatus) bool {
		for _, s := range ChangeKindStatuses[kind] {
			if s == st {
				return true
			}
		}
		return false
	}
	if !allowed(ChangeSuspend, PermitActive) || allowed(ChangeSuspend, PermitSuspended) || allowed(ChangeSuspend, PermitApplied) {
		t.Error("suspend is from ACTIVE only")
	}
	if !allowed(ChangeReinstate, PermitSuspended) || allowed(ChangeReinstate, PermitActive) {
		t.Error("reinstate is from SUSPENDED only")
	}
	for _, k := range []string{ChangeSuspend, ChangeRevoke, ChangeReinstate, ChangeVariation, ChangeCorrection} {
		for _, final := range []PermitStatus{PermitRevoked, PermitExpired, PermitRejected, PermitWithdrawn, PermitSurrendered} {
			if allowed(k, final) {
				t.Errorf("%s allowed from final status %s", k, final)
			}
		}
	}
	if !PermitRejected.Final() {
		t.Error("REJECTED must be final")
	}
}

func TestComputeAssurance_UnverifiedEvidenceDoesNotEstablishValidity(t *testing.T) {
	active := Permit{Status: PermitActive, ExpiresOn: "2027-01-01"}
	cases := []struct {
		name      string
		p         Permit
		grant     []GrantEvidenceState
		conflicts int
		today     string
		verif     string
		valid     bool
		blocked   bool
	}{
		{"no grant evidence", active, nil, 0, "2026-06-01", "NOT_CHECKED", false, false},
		{"unchecked", active, []GrantEvidenceState{{Status: "NOT_CHECKED", HasDigest: true}}, 0, "2026-06-01", "NOT_CHECKED", false, false},
		{"verified but no digest", active, []GrantEvidenceState{{Status: "VERIFIED"}}, 0, "2026-06-01", "NOT_CHECKED", false, false},
		{"verified", active, []GrantEvidenceState{{Status: "VERIFIED", HasDigest: true}}, 0, "2026-06-01", "VERIFIED", true, false},
		{"rejected", active, []GrantEvidenceState{{Status: "REJECTED", HasDigest: true}}, 0, "2026-06-01", "REJECTED", false, false},
		{"verified under conflict", active, []GrantEvidenceState{{Status: "VERIFIED", HasDigest: true}}, 1, "2026-06-01", "VERIFIED", false, true},
		{"verified past stored expiry", active, []GrantEvidenceState{{Status: "VERIFIED", HasDigest: true}}, 0, "2027-01-02", "VERIFIED", false, false},
		{"verified but suspended", Permit{Status: PermitSuspended}, []GrantEvidenceState{{Status: "VERIFIED", HasDigest: true}}, 0, "2026-06-01", "VERIFIED", false, false},
	}
	for _, c := range cases {
		a := ComputeAssurance(c.p, c.grant, c.conflicts, c.today)
		if a.EvidenceVerification != c.verif || a.ValidityEstablished != c.valid || a.CertificationBlocked != c.blocked {
			t.Errorf("%s: %+v", c.name, a)
		}
		if !a.ValidityEstablished && len(a.ValidityGaps) == 0 {
			t.Errorf("%s: not established but no gap is named", c.name)
		}
	}
}

func TestLifecycleRequestValidation(t *testing.T) {
	r := RejectApplicationRequest{Reason: "r"}
	if err := r.Validate("2026-06-01"); err == nil || !strings.Contains(err.Error(), "evidence_ref") {
		t.Errorf("a rejection with no evidence: %v", err)
	}
	f := AuthorityFactRequest{Field: "expires_on", Value: "not-a-date", Source: "s", EvidenceRef: "e"}
	if err := f.Validate("2026-06-01"); err == nil {
		t.Error("a date fact with a non-date value was accepted")
	}
	f = AuthorityFactRequest{Field: "STATUS", Value: "active", Source: "s", EvidenceRef: "e"}
	if err := f.Validate("2026-06-01"); err != nil || f.Field != "STATUS" {
		t.Errorf("status fact: %v", err)
	}
	f = AuthorityFactRequest{Field: "PERMIT_NO", Value: "X", Source: "", EvidenceRef: "e"}
	if err := f.Validate("2026-06-01"); err == nil {
		t.Error("a fact with no source was accepted")
	}
	v := VerifyEvidenceRequest{Status: "rejected"}
	if err := v.Validate(); err == nil {
		t.Error("a rejection without a note was accepted")
	}
	l := FilingLinkRequest{FilingID: "f", Relation: "x"}
	if err := l.Validate(); err == nil {
		t.Error("unknown relation accepted")
	}
	iss := RecordIssueRequest{PermitNo: "N", IssuedOn: "2026-01-01", EvidenceRef: "e", EvidenceDigest: "xyz"}
	if err := iss.Validate(); err == nil {
		t.Error("malformed digest accepted on grant")
	}
	iss = RecordIssueRequest{PermitNo: "N", IssuedOn: "2026-01-01", EvidenceRef: "e", ExpiryPrecision: "DECADE"}
	if err := iss.Validate(); err == nil {
		t.Error("unknown precision accepted on grant")
	}
	if PrecisionOrUnstated("") != "UNSTATED" || PrecisionOrUnstated("DAY") != "DAY" {
		t.Error("precision default")
	}
}
