package handler

import (
	"time"

	"zoiko.io/corporate-tax-svc/internal/domain"
)

// validateReturnDates checks the DATE fields of a new return, returning the
// refusal message or "" when they are usable.
func validateReturnDates(req domain.CreateTaxReturnRequest) string {
	fields := []struct{ name, value string }{
		{"accounting_period_start", req.AccountingPeriodStart},
		{"accounting_period_end", req.AccountingPeriodEnd},
		{"effective_from", req.EffectiveFrom},
	}
	parsed := map[string]time.Time{}
	for _, f := range fields {
		if f.value == "" {
			return f.name + " is required (YYYY-MM-DD)"
		}
		t, err := time.Parse("2006-01-02", f.value)
		if err != nil {
			return f.name + " must be a date (YYYY-MM-DD)"
		}
		parsed[f.name] = t
	}
	if parsed["accounting_period_end"].Before(parsed["accounting_period_start"]) {
		return "accounting_period_end must not be before accounting_period_start"
	}
	return ""
}
