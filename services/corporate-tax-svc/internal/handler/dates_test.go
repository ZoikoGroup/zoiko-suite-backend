package handler

import (
	"testing"

	"zoiko.io/corporate-tax-svc/internal/domain"
)

func TestValidateReturnDates(t *testing.T) {
	ok := domain.CreateTaxReturnRequest{AccountingPeriodStart: "2026-01-01", AccountingPeriodEnd: "2026-12-31", EffectiveFrom: "2026-12-15"}
	if msg := validateReturnDates(ok); msg != "" {
		t.Fatalf("valid dates refused: %s", msg)
	}
	cases := map[string]func(*domain.CreateTaxReturnRequest){
		"accounting_period_start is required (YYYY-MM-DD)":                 func(r *domain.CreateTaxReturnRequest) { r.AccountingPeriodStart = "" },
		"accounting_period_end must be a date (YYYY-MM-DD)":                func(r *domain.CreateTaxReturnRequest) { r.AccountingPeriodEnd = "31/12/2026" },
		"effective_from is required (YYYY-MM-DD)":                          func(r *domain.CreateTaxReturnRequest) { r.EffectiveFrom = "" },
		"accounting_period_end must not be before accounting_period_start": func(r *domain.CreateTaxReturnRequest) { r.AccountingPeriodEnd = "2025-12-31" },
	}
	for want, mutate := range cases {
		r := ok
		mutate(&r)
		if got := validateReturnDates(r); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
