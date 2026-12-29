package domain

import (
	"errors"
	"testing"
	"time"
)

func r5Valid() ProposeFeePolicyParams {
	return ProposeFeePolicyParams{TenantID: "t", LegalEntityID: "ent-1", SourceBankID: "BANK", CurrencyCode: "usd", FeeCurrency: "USD", AmountMin: "0", AmountMax: "1000.50",
		ChargeBearer: "our", FeeMethod: "capped", MaxFee: "2.50", EffectiveFrom: "2026-01-01", EffectiveTo: "2999-12-31", EvidenceRef: "schedule", ContractRef: "agreement-1",
		Reason: "tariff", ProposedBy: "treasurer-1", RequestKey: "k"}
}

func TestValidateFeePolicy(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	got, err := r5Valid().Validate(now)
	if err != nil || got.CurrencyCode != "USD" || got.ChargeBearer != "OUR" || got.FeeMethod != FeeMethodCapped || got.MaxFee != "2.5" || got.AmountMax != "1000.5" {
		t.Fatalf("valid: %+v %v", got, err)
	}
	zero := r5Valid()
	zero.FeeMethod, zero.MaxFee, zero.CoveredFeeTypes = "CERTIFIED_ZERO", "0", "all bank charges"
	if _, err := zero.Validate(now); err != nil {
		t.Fatalf("certified zero: %v", err)
	}
	for name, edit := range map[string]func(p *ProposeFeePolicyParams){
		"no entity":               func(p *ProposeFeePolicyParams) { p.LegalEntityID = "" },
		"no bank":                 func(p *ProposeFeePolicyParams) { p.SourceBankID = " " },
		"unknown bearer":          func(p *ProposeFeePolicyParams) { p.ChargeBearer = "ALL" },
		"quoted":                  func(p *ProposeFeePolicyParams) { p.FeeMethod = "QUOTED" },
		"fee in another currency": func(p *ProposeFeePolicyParams) { p.FeeCurrency = "EUR" },
		"no evidence":             func(p *ProposeFeePolicyParams) { p.EvidenceRef = "" },
		"no contract":             func(p *ProposeFeePolicyParams) { p.ContractRef = "" },
		"no reason":               func(p *ProposeFeePolicyParams) { p.Reason = "" },
		"no key":                  func(p *ProposeFeePolicyParams) { p.RequestKey = "" },
		"capped at zero":          func(p *ProposeFeePolicyParams) { p.MaxFee = "0" },
		"negative cap":            func(p *ProposeFeePolicyParams) { p.MaxFee = "-1" },
		"unbounded cap text":      func(p *ProposeFeePolicyParams) { p.MaxFee = "1/3" },
		"five decimals":           func(p *ProposeFeePolicyParams) { p.MaxFee = "1.00001" },
		"band inverted":           func(p *ProposeFeePolicyParams) { p.AmountMin, p.AmountMax = "10", "5" },
		"band max zero":           func(p *ProposeFeePolicyParams) { p.AmountMax = "0" },
		"negative band":           func(p *ProposeFeePolicyParams) { p.AmountMin = "-1" },
		"no expiry":               func(p *ProposeFeePolicyParams) { p.EffectiveTo = "" },
		"bad date":                func(p *ProposeFeePolicyParams) { p.EffectiveFrom = "2026-02-30" },
		"window inverted":         func(p *ProposeFeePolicyParams) { p.EffectiveFrom, p.EffectiveTo = "2027-01-01", "2026-01-01" },
		"already expired":         func(p *ProposeFeePolicyParams) { p.EffectiveFrom, p.EffectiveTo = "2020-01-01", "2026-12-21" },
		"zero route with a fee":   func(p *ProposeFeePolicyParams) { p.FeeMethod, p.CoveredFeeTypes = "CERTIFIED_ZERO", "x" },
		"zero route names none":   func(p *ProposeFeePolicyParams) { p.FeeMethod, p.MaxFee = "CERTIFIED_ZERO", "0" },
	} {
		p := r5Valid()
		edit(&p)
		if _, err := p.Validate(now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A window ending today is still in force.
	today := r5Valid()
	today.EffectiveTo = "2026-12-22"
	if _, err := today.Validate(now); err != nil {
		t.Fatalf("ends today: %v", err)
	}
}

func TestComputeFeeBasis(t *testing.T) {
	for _, tc := range []struct {
		bearer                  string
		amount, fee             Decimal
		additional, max, credit Decimal
		err                     error
	}{
		{"OUR", "100", "2.5", "2.5", "102.5", "100", nil},
		{"SHA", "100.10", "1.25", "1.25", "101.35", "100.10", nil},
		{"BEN", "100", "2.5", "0", "100", "97.5", nil},
		{"BEN", "100", "100", "", "", "", ErrFeeBeneficiaryCredit},
		{"BEN", "100", "150", "", "", "", ErrFeeBeneficiaryCredit},
		{"OUR", "100", "0", "0", "100", "100", nil},
		{"XXX", "100", "1", "", "", "", ErrChargeBearerInvalid},
	} {
		b, err := ComputeFeeBasis(tc.bearer, tc.amount, tc.fee)
		if !errors.Is(err, tc.err) {
			t.Errorf("%s %s: %v, want %v", tc.bearer, tc.amount, err, tc.err)
			continue
		}
		if err == nil && (b.AdditionalPayerDebit != tc.additional || b.MaxPayerDebit != tc.max || b.ExpectedBeneficiaryCredit != tc.credit || b.MaxFee != tc.fee) {
			t.Errorf("%s: %+v", tc.bearer, b)
		}
	}
}

func TestRailChargeCode(t *testing.T) {
	for b, want := range map[string]string{"OUR": "DEBT", "SHA": "SHAR", "BEN": "CRED"} {
		if got, err := RailChargeCode(b); err != nil || got != want {
			t.Errorf("%s: %q %v", b, got, err)
		}
	}
	if _, err := RailChargeCode("our"); !errors.Is(err, ErrChargeBearerInvalid) {
		t.Fatalf("unmapped: %v", err)
	}
}
