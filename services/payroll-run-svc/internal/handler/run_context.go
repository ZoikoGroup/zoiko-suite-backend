package handler

import (
	"regexp"
	"strings"
	"time"

	"zoiko.io/payroll-run-svc/internal/domain"
)

var (
	jurisdictionRe = regexp.MustCompile(`^[A-Z]{2}$`)
	currencyRe     = regexp.MustCompile(`^[A-Z]{3}$`)
)

// validateRunContext checks the optional run context on an initiate request and
// normalises it in place (trimmed). It returns a message for the first problem,
// or "" when the context is acceptable. Every field is optional; a value that is
// present must be well formed, and a pack version needs an effective date and the
// reverse, so a run never carries half a pack reference.
func validateRunContext(req *domain.InitiatePayrollRunRequest) string {
	req.JurisdictionCode = strings.TrimSpace(req.JurisdictionCode)
	req.PaymentCurrency = strings.TrimSpace(req.PaymentCurrency)
	req.CountryPackVersion = strings.TrimSpace(req.CountryPackVersion)
	req.CountryPackEffectiveDate = strings.TrimSpace(req.CountryPackEffectiveDate)
	req.PayerAccountRef = strings.TrimSpace(req.PayerAccountRef)

	if req.JurisdictionCode != "" && !jurisdictionRe.MatchString(req.JurisdictionCode) {
		return "jurisdiction_code must be a 2-letter uppercase ISO 3166-1 code, e.g. GB"
	}
	if req.PaymentCurrency != "" && !currencyRe.MatchString(req.PaymentCurrency) {
		return "payment_currency must be a 3-letter uppercase ISO 4217 code, e.g. GBP"
	}
	if len(req.PayerAccountRef) > 100 {
		return "payer_account_ref must be at most 100 characters"
	}
	if len(req.CountryPackVersion) > 100 {
		return "country_pack_version must be at most 100 characters"
	}
	if (req.CountryPackVersion == "") != (req.CountryPackEffectiveDate == "") {
		return "country_pack_version and country_pack_effective_date must be given together"
	}
	if req.CountryPackEffectiveDate != "" {
		if _, err := time.Parse("2006-01-02", req.CountryPackEffectiveDate); err != nil {
			return "country_pack_effective_date must be a valid YYYY-MM-DD date"
		}
	}
	return ""
}

// optStr maps "" to nil so an absent value is stored as NULL, never as an empty string.
func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
