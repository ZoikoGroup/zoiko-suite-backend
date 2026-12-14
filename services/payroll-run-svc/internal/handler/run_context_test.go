package handler

import (
	"strings"
	"testing"

	"zoiko.io/payroll-run-svc/internal/domain"
)

func TestValidateRunContext(t *testing.T) {
	ok := domain.InitiatePayrollRunRequest{}
	if m := validateRunContext(&ok); m != "" {
		t.Fatalf("empty context must be accepted, got %q", m)
	}

	full := domain.InitiatePayrollRunRequest{
		JurisdictionCode: " GB ", PaymentCurrency: "GBP",
		CountryPackVersion: "UK-2026.1", CountryPackEffectiveDate: "2026-04-06",
	}
	if m := validateRunContext(&full); m != "" {
		t.Fatalf("full context rejected: %q", m)
	}
	if full.JurisdictionCode != "GB" {
		t.Errorf("jurisdiction not trimmed: %q", full.JurisdictionCode)
	}

	cases := map[string]domain.InitiatePayrollRunRequest{
		"jurisdiction_code": {JurisdictionCode: "gb"},
		"payment_currency":  {PaymentCurrency: "gbp"},
		"together":          {CountryPackVersion: "v1"},
		"together ":         {CountryPackEffectiveDate: "2026-04-06"},
		"YYYY-MM-DD":        {CountryPackVersion: "v1", CountryPackEffectiveDate: "2026-02-30"},
		"payer_account_ref": {PayerAccountRef: strings.Repeat("a", 101)},
		"at most 100":       {CountryPackVersion: strings.Repeat("x", 101), CountryPackEffectiveDate: "2026-04-06"},
	}
	for want, req := range cases {
		req := req
		if m := validateRunContext(&req); !strings.Contains(m, strings.TrimSpace(want)) {
			t.Errorf("want message containing %q, got %q", want, m)
		}
	}
}

func TestOptStr(t *testing.T) {
	if optStr("") != nil {
		t.Error("empty string must become nil")
	}
	if p := optStr("GB"); p == nil || *p != "GB" {
		t.Error("value must be kept")
	}
}
