package domain

import (
	"strings"
	"testing"
	"time"
)

// Every profile, limit, capacity and amount here is SYNTHETIC test data.

func i64(v int64) *int64 { return &v }
func ip(v int) *int      { return &v }

func synthProfile() *SigningAuthorityProfile {
	return &SigningAuthorityProfile{
		ProfileID: "sap-1", ProfileKey: "SYNTH", ProfileVersion: 1, ContractType: ContractTypeOther, LegalEntityID: "le-1",
		Currency: "EUR", MinorExponent: 2, AllowedCapacities: []string{"Director", "Authorised Signatory"},
		SingleSignerLimitMinor: 100000, JointSignerLimitMinor: i64(500000), JointMinSignatories: ip(2),
		BoardResolutionAboveMinor: i64(300000), EffectiveFrom: "2020-01-01", Status: AuthorityProfileApproved,
	}
}

func synthInput(value float64, sigs ...Signatory) AuthorityInput {
	return AuthorityInput{ContractType: ContractTypeOther, LegalEntityID: "le-1", Currency: "EUR", TotalValue: value, ExecutedOn: "2026-06-01", Signatories: sigs}
}

func own(name, capacity, validTo string) Signatory {
	return Signatory{Name: name, Capacity: capacity, Party: "OWN_ENTITY", PrincipalID: "p-" + strings.ToLower(name), AuthorityValidTo: validTo}
}

func has(ev AuthorityEvaluation, code string) bool {
	for _, r := range ev.Reasons {
		if r == code {
			return true
		}
	}
	return false
}

func TestEvaluateAuthority(t *testing.T) {
	now := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		mut    func(*SigningAuthorityProfile, *AuthorityInput)
		value  float64
		sigs   []Signatory
		status string
		reason string
	}{
		{"within single limit", nil, 1000, []Signatory{own("A", "Director", "2027-01-01")}, AuthoritySufficient, ""},
		{"exactly at the limit", nil, 1000.00, []Signatory{own("A", "Director", "2027-01-01")}, AuthoritySufficient, ""},
		{"above single limit, one signer", nil, 1000.01, []Signatory{own("A", "Director", "2027-01-01")}, AuthorityInsufficient, ReasonJointSignatureNeeded},
		{"above single limit, two signers", nil, 2000, []Signatory{own("A", "Director", "2027-01-01"), own("B", "Director", "2027-01-01")}, AuthoritySufficient, ""},
		{"the same person twice is one signer", nil, 2000, []Signatory{own("A", "Director", "2027-01-01"), own("A", "Director", "2027-01-01")}, AuthorityInsufficient, ReasonJointSignatureNeeded},
		{"above the joint limit", nil, 5000.01, []Signatory{own("A", "Director", "2027-01-01"), own("B", "Director", "2027-01-01")}, AuthorityInsufficient, ReasonAboveLimit},
		{"capacity not allowed", nil, 10, []Signatory{own("A", "Intern", "2027-01-01")}, AuthorityInsufficient, ReasonCapacityNotAllowed},
		{"authority expired before signing", nil, 10, []Signatory{own("A", "Director", "2026-05-31")}, AuthorityInsufficient, ReasonAuthorityExpired},
		{"authority expiry not stated blocks", nil, 10, []Signatory{own("A", "Director", "")}, AuthorityBlockedInput, ReasonAuthorityExpiryUnset},
		{"authority valid on the day of signing", nil, 10, []Signatory{own("A", "Director", "2026-06-01")}, AuthoritySufficient, ""},
		{"no own-entity signatory", nil, 10, []Signatory{{Name: "C", Capacity: "Director", Party: "COUNTERPARTY"}}, AuthorityInsufficient, ReasonNoOwnSignatory},
		{"value missing blocks", nil, 0, []Signatory{own("A", "Director", "2027-01-01")}, AuthorityBlockedInput, ReasonValueMissing},
		{"currency missing blocks", func(_ *SigningAuthorityProfile, in *AuthorityInput) { in.Currency = "" }, 10, []Signatory{own("A", "Director", "2027-01-01")}, AuthorityBlockedInput, ReasonCurrencyMissing},
		{"other currency blocks, no FX", func(_ *SigningAuthorityProfile, in *AuthorityInput) { in.Currency = "USD" }, 10, []Signatory{own("A", "Director", "2027-01-01")}, AuthorityBlockedInput, ReasonCurrencyAmbiguous},
		{"value not exact in minor units blocks", nil, 10.005, []Signatory{own("A", "Director", "2027-01-01")}, AuthorityBlockedInput, ReasonValueNotExact},
		{"board resolution required above its threshold", nil, 3500, []Signatory{own("A", "Director", "2027-01-01"), own("B", "Director", "2027-01-01")}, AuthorityInsufficient, ReasonBoardResolution},
		{"no joint option: above single is above limit", func(p *SigningAuthorityProfile, _ *AuthorityInput) {
			p.JointSignerLimitMinor, p.JointMinSignatories = nil, nil
		}, 2000, []Signatory{own("A", "Director", "2027-01-01"), own("B", "Director", "2027-01-01")}, AuthorityInsufficient, ReasonAboveLimit},
		{"zero limit allows no value", func(p *SigningAuthorityProfile, _ *AuthorityInput) {
			p.SingleSignerLimitMinor, p.JointSignerLimitMinor, p.JointMinSignatories = 0, nil, nil
		}, 1, []Signatory{own("A", "Director", "2027-01-01")}, AuthorityInsufficient, ReasonAboveLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, in := synthProfile(), synthInput(tc.value, tc.sigs...)
			if tc.mut != nil {
				tc.mut(p, &in)
			}
			ev := EvaluateAuthority(p, in, now)
			if ev.Status != tc.status {
				t.Fatalf("status = %s (%v), want %s", ev.Status, ev.Reasons, tc.status)
			}
			if tc.reason != "" && !has(ev, tc.reason) {
				t.Fatalf("reasons %v lack %s", ev.Reasons, tc.reason)
			}
			if tc.status == AuthoritySufficient && len(ev.Reasons) != 0 {
				t.Fatalf("a sufficient evaluation carries no reasons: %v", ev.Reasons)
			}
		})
	}
}

func TestEvaluateAuthority_NeverReportsWhatItCannotSee(t *testing.T) {
	ev := EvaluateAuthority(synthProfile(), synthInput(10, own("A", "Director", "2027-01-01")), time.Now())
	if ev.Status != AuthoritySufficient {
		t.Fatal(ev.Reasons)
	}
	for name, v := range map[string]string{"delegation": ev.DelegationChain, "revocation": ev.RevocationAtSigning, "aggregate": ev.AggregateExposure} {
		if v != "NOT_CHECKED" {
			t.Fatalf("%s = %q: the platform does not check it and must say so", name, v)
		}
	}
}

func TestEvaluateAuthority_BoardResolutionStatedIsNotVerified(t *testing.T) {
	in := synthInput(3500, own("A", "Director", "2027-01-01"), own("B", "Director", "2027-01-01"))
	in.BoardResolutionRef = "BR-SYNTH-1"
	ev := EvaluateAuthority(synthProfile(), in, time.Now())
	if ev.Status != AuthoritySufficient || ev.BoardResolution != "STATED_NOT_VERIFIED" {
		t.Fatalf("%s %s %v", ev.Status, ev.BoardResolution, ev.Reasons)
	}
}

func TestSelectAuthorityProfile(t *testing.T) {
	usd := *synthProfile()
	usd.ProfileID, usd.Currency = "sap-usd", "USD"
	retired := *synthProfile()
	retired.ProfileID, retired.Status = "sap-ret", AuthorityProfileRetired
	profiles := []SigningAuthorityProfile{*synthProfile(), usd, retired}
	in := synthInput(10)
	if p, amb := SelectAuthorityProfile(profiles, in); p == nil || p.ProfileID != "sap-1" || amb {
		t.Fatalf("EUR: %+v %v", p, amb)
	}
	in.Currency = "GBP"
	if p, amb := SelectAuthorityProfile(profiles, in); p != nil || !amb {
		t.Fatalf("GBP has profiles for the entity but not the currency: %+v %v", p, amb)
	}
	in.Currency, in.LegalEntityID = "EUR", "le-other"
	if p, amb := SelectAuthorityProfile(profiles, in); p != nil || amb {
		t.Fatal("another legal entity has no profile at all")
	}
	in.LegalEntityID, in.ExecutedOn = "le-1", "2019-01-01"
	if p, _ := SelectAuthorityProfile(profiles, in); p != nil {
		t.Fatal("a profile is not in effect before its effective_from")
	}
}

func TestCreateSigningAuthorityProfileRequest_NoImplicitUnlimitedAuthority(t *testing.T) {
	ok := func() CreateSigningAuthorityProfileRequest {
		return CreateSigningAuthorityProfileRequest{ProfileKey: "SYNTH-1", ContractType: ContractTypeOther, LegalEntityID: "le-1", Currency: "eur",
			MinorExponent: ip(2), AllowedCapacities: []string{"Director"}, SingleSignerLimitMinor: i64(1000), LegalSourceRef: "SYNTH", EffectiveFrom: "2026-01-01"}
	}
	r := ok()
	if err := r.Validate(); err != nil || r.Currency != "EUR" {
		t.Fatalf("valid request: %v %s", err, r.Currency)
	}
	for name, mut := range map[string]func(*CreateSigningAuthorityProfileRequest){
		"limit not stated":    func(r *CreateSigningAuthorityProfileRequest) { r.SingleSignerLimitMinor = nil },
		"negative limit":      func(r *CreateSigningAuthorityProfileRequest) { r.SingleSignerLimitMinor = i64(-1) },
		"exponent not stated": func(r *CreateSigningAuthorityProfileRequest) { r.MinorExponent = nil },
		"no capacities":       func(r *CreateSigningAuthorityProfileRequest) { r.AllowedCapacities = []string{" "} },
		"no entity":           func(r *CreateSigningAuthorityProfileRequest) { r.LegalEntityID = "" },
		"bad currency":        func(r *CreateSigningAuthorityProfileRequest) { r.Currency = "EURO" },
		"joint limit alone":   func(r *CreateSigningAuthorityProfileRequest) { r.JointSignerLimitMinor = i64(5000) },
		"joint below single": func(r *CreateSigningAuthorityProfileRequest) {
			r.JointSignerLimitMinor, r.JointMinSignatories = i64(10), ip(2)
		},
		"joint of one": func(r *CreateSigningAuthorityProfileRequest) {
			r.JointSignerLimitMinor, r.JointMinSignatories = i64(5000), ip(1)
		},
		"no legal source": func(r *CreateSigningAuthorityProfileRequest) { r.LegalSourceRef = "" },
		"window reversed": func(r *CreateSigningAuthorityProfileRequest) { e := "2025-01-01"; r.EffectiveTo = &e },
	} {
		r := ok()
		mut(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}
