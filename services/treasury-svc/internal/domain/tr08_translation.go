package domain

// Tracker TR-08 (SPEC_DEVIATIONS A15, B41; CTO directive ZS-FIN-CTO-002 T11): a cash position counts the entity's
// accounts in every currency, translating each into the reporting currency at REF-03's approved SPOT rate. A balance
// that cannot be translated is excluded from every total, listed with its reason, and makes the position partial: it
// is never published as complete. A reporting total is not transferable funds; payment authorization keeps reading
// the payer account's native currency (BalanceEligibleForCommitment), never a translated figure.

import (
	"fmt"
	"sort"
	"time"
)

// CashTranslationPolicyVersion names the translation rule a position was calculated under: REF-03 SPOT at the
// position's as-of, the direct pair only (no inversion or triangulation: no approved rule exists), within the
// FX_RATE_MAX_AGE_DAYS freshness policy; exact products; each figure rounded once to the reporting currency's minor
// units, half away from zero (directive T11 proposes it; the Controller ratifies), with the difference between the
// rounded total and its rounded lines kept as an explicit residual.
const CashTranslationPolicyVersion = "ZS-TR-T11-interim-v1"

// Exclusion reasons.
const (
	TranslationRateMissing        = "RATE_MISSING"         // REF-03 has no approved direct SPOT rate within the freshness policy
	TranslationRateSourceDisabled = "RATE_SOURCE_DISABLED" // FX_RATE_SOURCE_MODE is not registry: no approved source
	TranslationRateUnavailable    = "RATE_UNAVAILABLE"     // REF-03 could not be asked
	TranslationRateInvalid        = "RATE_INVALID"         // REF-03's rate is not a positive terminating decimal
)

// ErrTranslationRateInvalid: REF-03 answered a rate that cannot be used exactly.
var ErrTranslationRateInvalid = errorString("the REF-03 rate is not a positive terminating decimal")

// ErrCashPositionTranslationPartial: a position that excludes a balance it could not translate is partial and is
// never published (directive T11: "never present partial as complete"). Recalculate once the rate exists.
var ErrCashPositionTranslationPartial = errorString("cash position snapshot excludes balances it could not translate and cannot be published")

// TranslationRate is one REF-03 observation a position translated at: base is the account's currency, quote the
// reporting currency, Rate the exact quote units per base unit.
type TranslationRate struct {
	RateID     string    `json:"rate_id"`
	Source     string    `json:"source"`
	RateType   string    `json:"rate_type"`
	Base       string    `json:"base"`
	Quote      string    `json:"quote"`
	Rate       Decimal   `json:"rate"`
	MarketDate time.Time `json:"market_date"`
}

// LineTranslation is how one account line reached the reporting currency.
type LineTranslation struct {
	TranslationRate
	// TranslatedBalance is the line's balance times the rate, rounded to the reporting currency's minor units:
	// display only. The position's total is the exact sum rounded once.
	TranslatedBalance Decimal `json:"translated_balance"`
}

// TranslationExclusion is an account balance left out of every figure because it could not be translated.
type TranslationExclusion struct {
	BankAccountID string    `json:"bank_account_id"`
	AccountName   string    `json:"account_name"`
	Currency      string    `json:"currency"`
	NativeBalance Decimal   `json:"native_balance"`
	AsOfTimestamp time.Time `json:"as_of_timestamp"`
	Reason        string    `json:"reason"`
	Detail        string    `json:"detail,omitempty"`
}

// CashTranslation is the translation part of a calculation: what the store needs to translate the restrictions it
// derives, and what the snapshot records.
type CashTranslation struct {
	PolicyVersion       string
	ReportingMinorUnits int
	// Rates holds the rate of every translated currency; the reporting currency is not in it.
	Rates            map[string]TranslationRate
	Exclusions       []TranslationExclusion
	NativeBankTotals map[string]Decimal
	RoundingResidual Decimal
}

// Partial reports whether a balance was left out.
func (t *CashTranslation) Partial() bool { return t != nil && len(t.Exclusions) > 0 }

// Currencies are the currencies counted in the position: the reporting currency and every translated one, sorted.
func (t *CashTranslation) Currencies(reporting string) []string {
	out := []string{reporting}
	if t != nil {
		for c := range t.Rates {
			if c != reporting {
				out = append(out, c)
			}
		}
	}
	sort.Strings(out[1:])
	return out
}

// TranslateExact is amount (in currency) in the reporting currency, unrounded. The reporting currency itself is
// returned as is.
func (t *CashTranslation) TranslateExact(currency, reporting string, amount Decimal) (Decimal, error) {
	if currency == reporting {
		return amount.OrZero(), nil
	}
	if t == nil {
		return "", fmt.Errorf("no translation for %s", currency)
	}
	rate, ok := t.Rates[currency]
	if !ok {
		return "", fmt.Errorf("no rate for %s", currency)
	}
	return amount.OrZero().Mul(rate.Rate)
}

// TranslateSum translates per-currency amounts and rounds their exact sum once, half away from zero, to the
// reporting currency's minor units: one rounding per figure, never a sum of rounded parts.
func (t *CashTranslation) TranslateSum(byCurrency map[string]Decimal, reporting string) (Decimal, error) {
	total, translated := Decimal("0"), false
	keys := make([]string, 0, len(byCurrency))
	for c := range byCurrency {
		keys = append(keys, c)
	}
	sort.Strings(keys)
	for _, c := range keys {
		v, err := t.TranslateExact(c, reporting, byCurrency[c])
		if err != nil {
			return "", err
		}
		if total, err = total.Add(v); err != nil {
			return "", err
		}
		translated = translated || (c != reporting && !byCurrency[c].IsZero())
	}
	// Reporting-currency amounts alone are summed exactly, as before translation existed.
	if !translated {
		return total, nil
	}
	return total.Rounded(t.ReportingMinorUnits)
}

// MaxReportingMinorUnits is the scale of the position's figure columns (NUMERIC(20,4), migration 000008): a
// reporting currency with more minor units would be rounded by the database a second time, so it is refused.
const MaxReportingMinorUnits = 4

// ErrReportingCurrencyTooPrecise backs MaxReportingMinorUnits.
var ErrReportingCurrencyTooPrecise = errorString("the reporting currency has more minor units than a cash position records")
