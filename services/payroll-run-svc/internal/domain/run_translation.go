package domain

// Reporting-currency translation of a payroll run (spec ZS-PP-PAY-021-R F10, AT-10, D06).
//
// The run's local amounts are the cash obligation and are never replaced: a translation is a
// separate, presentation-only view that always carries the rate, its source and set, the
// valuation date and the basis that chose that date. Which reporting currency, which rate type
// and which date basis apply are owner decisions (D06) read from configuration; nothing here
// defaults them. Rates come from tenant-entity-registry-svc (REF-03), approved sets only.

import (
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// Date bases: which date of the run the rate is valued at.
const (
	FXDateBasisPayDate     = "PAY_DATE"
	FXDateBasisPeriodEnd   = "PERIOD_END"
	FXDateBasisPeriodStart = "PERIOD_START"
)

// Translation states.
const (
	// TranslationNotConfigured: the deployment has no complete reporting-FX policy (D06 open).
	TranslationNotConfigured = "NOT_CONFIGURED"
	// TranslationPolicyInvalid: a policy is set but a value in it is not one the service knows.
	TranslationPolicyInvalid = "POLICY_INVALID"
	// TranslationLocalCurrencyUnknown: the run has no payment currency, which is never inferred.
	TranslationLocalCurrencyUnknown = "LOCAL_CURRENCY_UNKNOWN"
	// TranslationMixedCurrency: slips are in more than one currency; they are not summed silently.
	TranslationMixedCurrency = "MIXED_CURRENCY"
	// TranslationSameCurrency: the run is already in the reporting currency; no rate is involved.
	TranslationSameCurrency = "SAME_CURRENCY"
	// TranslationRateMissing: the registry has no approved rate for the pair, type and date.
	TranslationRateMissing = "RATE_MISSING"
	// TranslationRefused: the registry refused to answer this caller.
	TranslationRefused = "REFUSED"
	// TranslationUnavailable: the registry could not be reached or answered something unusable.
	TranslationUnavailable = "UNAVAILABLE"
	// TranslationTranslated: translated with the rate shown.
	TranslationTranslated = "TRANSLATED"
)

// FXPolicy is the deployment's reporting-FX policy (owner decision D06).
type FXPolicy struct {
	ReportingCurrency string `json:"reporting_currency,omitempty"`
	RateType          string `json:"rate_type,omitempty"`
	DateBasis         string `json:"date_basis,omitempty"`
	SetName           string `json:"set_name,omitempty"`
	Via               string `json:"via,omitempty"`
}

var fxCurrencyShape = regexp.MustCompile(`^[A-Z]{3}$`)

// knownRateTypes are tenant-entity-registry-svc's REF-03 rate types.
var knownRateTypes = map[string]bool{"SPOT": true, "AVERAGE": true, "CLOSING": true, "TAX": true, "CONTRACTUAL": true, "OTHER_GOVERNED": true}

// Missing names the policy settings that are not set. Translation is off until all are.
func (p FXPolicy) Missing() []string {
	var out []string
	if p.ReportingCurrency == "" {
		out = append(out, "PAYROLL_REPORTING_CURRENCY")
	}
	if p.RateType == "" {
		out = append(out, "PAYROLL_FX_RATE_TYPE")
	}
	if p.DateBasis == "" {
		out = append(out, "PAYROLL_FX_DATE_BASIS")
	}
	return out
}

// Problems lists the set values that are not valid.
func (p FXPolicy) Problems() []string {
	var out []string
	if p.ReportingCurrency != "" && !fxCurrencyShape.MatchString(p.ReportingCurrency) {
		out = append(out, "PAYROLL_REPORTING_CURRENCY must be an ISO 4217 code")
	}
	if p.RateType != "" && !knownRateTypes[p.RateType] {
		out = append(out, "PAYROLL_FX_RATE_TYPE must be SPOT, AVERAGE, CLOSING, TAX, CONTRACTUAL or OTHER_GOVERNED")
	}
	switch p.DateBasis {
	case "", FXDateBasisPayDate, FXDateBasisPeriodEnd, FXDateBasisPeriodStart:
	default:
		out = append(out, "PAYROLL_FX_DATE_BASIS must be PAY_DATE, PERIOD_END or PERIOD_START")
	}
	if p.Via != "" && !fxCurrencyShape.MatchString(p.Via) {
		out = append(out, "PAYROLL_FX_VIA must be an ISO 4217 code")
	}
	return out
}

// ValuationDate is the run date the policy's basis names.
func (p FXPolicy) ValuationDate(run *PayrollRun) (string, error) {
	var d string
	switch p.DateBasis {
	case FXDateBasisPayDate:
		d = run.PayDate
	case FXDateBasisPeriodEnd:
		d = run.PayPeriodEnd
	case FXDateBasisPeriodStart:
		d = run.PayPeriodStart
	default:
		return "", fmt.Errorf("no date basis")
	}
	if len(d) < 10 {
		return "", fmt.Errorf("the run has no %s", strings.ToLower(strings.ReplaceAll(p.DateBasis, "_", " ")))
	}
	return d[:10], nil
}

// FXComponent is one approved observation a rate was built from, as the registry reports it.
type FXComponent struct {
	ObservationID string `json:"observation_id"`
	BaseCurrency  string `json:"base_currency"`
	QuoteCurrency string `json:"quote_currency"`
	Rate          string `json:"rate"`
	Direction     string `json:"direction"`
	SourceID      string `json:"source_id"`
	SetID         string `json:"set_id"`
	SetVersion    int    `json:"set_version"`
	MarketDate    string `json:"market_date"`
}

// FXRate is the registry's rate with how it was reached (direct, inverse or cross).
type FXRate struct {
	BaseCurrency  string        `json:"base_currency"`
	QuoteCurrency string        `json:"quote_currency"`
	RateType      string        `json:"rate_type"`
	MarketDate    string        `json:"market_date"`
	Rate          string        `json:"rate"`
	Method        string        `json:"method"`
	Formula       string        `json:"formula"`
	Rounding      string        `json:"rounding,omitempty"`
	Exact         string        `json:"exact,omitempty"`
	Components    []FXComponent `json:"components"`
}

// RunAmounts are a run's totals as exact decimal strings.
type RunAmounts struct {
	Gross                 string  `json:"total_gross_pay"`
	Net                   string  `json:"total_net_pay"`
	TaxDeductions         string  `json:"total_tax_deductions"`
	OtherDeductions       string  `json:"total_other_deductions"`
	EmployerContributions *string `json:"total_employer_contributions,omitempty"`
}

// LocalAmounts reads the run's stored totals. They are kept to two decimals (the calculation
// snapshot hashes them that way), so that is the exact value.
func LocalAmounts(run *PayrollRun) RunAmounts {
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
	a := RunAmounts{Gross: f(run.TotalGrossPay), Net: f(run.TotalNetPay), TaxDeductions: f(run.TotalTaxDeductions), OtherDeductions: f(run.TotalOtherDeductions)}
	if run.TotalEmployerContributions != nil {
		s := f(*run.TotalEmployerContributions)
		a.EmployerContributions = &s
	}
	return a
}

// TranslateAmounts multiplies each amount by rate exactly. Both are terminating decimals, so
// the product is too and nothing is rounded; rounding to the reporting currency's minor unit is
// left to presentation, which shows the exact value beside it.
func TranslateAmounts(a RunAmounts, rate string) (RunAmounts, error) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(rate))
	if !ok || r.Sign() <= 0 {
		return RunAmounts{}, fmt.Errorf("rate %q is not a positive decimal", rate)
	}
	var err error
	mul := func(s string) string {
		v, ok := new(big.Rat).SetString(s)
		if !ok {
			err = fmt.Errorf("amount %q is not a decimal", s)
			return ""
		}
		return exactDecimal(v.Mul(v, r))
	}
	out := RunAmounts{Gross: mul(a.Gross), Net: mul(a.Net), TaxDeductions: mul(a.TaxDeductions), OtherDeductions: mul(a.OtherDeductions)}
	if a.EmployerContributions != nil {
		s := mul(*a.EmployerContributions)
		out.EmployerContributions = &s
	}
	return out, err
}

// exactDecimal renders a terminating decimal without loss or trailing zeros. An amount of two
// decimals times a rate of at most 18 decimals has at most 20, so 20 places are exact.
func exactDecimal(v *big.Rat) string {
	s := v.FloatString(20)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "-0" {
		s = "0"
	}
	return s
}

// RunTranslation is a run's reporting-currency view (F10). Local is always present and is the
// cash obligation; Translated is set only when Status is TRANSLATED or SAME_CURRENCY.
type RunTranslation struct {
	PayrollRunID      string      `json:"payroll_run_id"`
	LocalCurrency     string      `json:"local_currency,omitempty"`
	Local             RunAmounts  `json:"local"`
	Policy            FXPolicy    `json:"policy"`
	ReportingCurrency string      `json:"reporting_currency,omitempty"`
	ValuationDate     string      `json:"valuation_date,omitempty"`
	Status            string      `json:"status"`
	Reason            string      `json:"reason"`
	Rate              *FXRate     `json:"rate,omitempty"`
	Translated        *RunAmounts `json:"translated,omitempty"`
	Rounding          string      `json:"rounding"`
	PresentationOnly  bool        `json:"presentation_only"`
	Note              string      `json:"note"`
}

// TranslationRounding states what was done to the translated amounts.
const TranslationRounding = "none: each amount is the exact product of the local amount and the rate; any rounding to the reporting currency's minor unit is display only"
