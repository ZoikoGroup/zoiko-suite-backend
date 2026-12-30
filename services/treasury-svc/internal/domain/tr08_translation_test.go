package domain

import (
	"fmt"
	"testing"
)

func tr08Translation(units int, rates map[string]string) *CashTranslation {
	t := &CashTranslation{PolicyVersion: CashTranslationPolicyVersion, ReportingMinorUnits: units, Rates: map[string]TranslationRate{}}
	for c, r := range rates {
		t.Rates[c] = TranslationRate{Base: c, Quote: "USD", Rate: Decimal(r)}
	}
	return t
}

// One rounding per figure, of the exact sum, half away from zero.
func TestTranslateSum_RoundsTheExactSumOnce(t *testing.T) {
	tr := tr08Translation(2, map[string]string{"EUR": "1", "JPY": "0.0067"})
	for _, tc := range []struct {
		in   map[string]Decimal
		want Decimal
	}{
		// 0.004 + 0.004 = 0.008 -> 0.01; rounding each first would give 0.00.
		{map[string]Decimal{"EUR": "0.004", "USD": "0.004"}, "0.01"},
		{map[string]Decimal{"EUR": "0.005"}, "0.01"},
		{map[string]Decimal{"EUR": "-0.005"}, "-0.01"},
		{map[string]Decimal{"EUR": "0.0049"}, "0"},
		{map[string]Decimal{"JPY": "150"}, "1.01"}, // 1.005
		// The reporting currency alone is exact, as before translation existed.
		{map[string]Decimal{"USD": "1.2345"}, "1.2345"},
		// A translated currency with nothing in it does not round the reporting figure.
		{map[string]Decimal{"USD": "1.2345", "EUR": "0"}, "1.2345"},
		{map[string]Decimal{}, "0"},
	} {
		got, err := tr.TranslateSum(tc.in, "USD")
		if err != nil || got != tc.want {
			t.Errorf("%v: got %q %v, want %q", tc.in, got, err, tc.want)
		}
	}
	if got, _ := tr08Translation(0, map[string]string{"USD": "150.5"}).TranslateSum(map[string]Decimal{"USD": "10.55"}, "JPY"); got != "1588" {
		t.Errorf("zero-decimal reporting currency: %q", got)
	}
}

func TestTranslateSum_NeverInventsARate(t *testing.T) {
	tr := tr08Translation(2, map[string]string{"EUR": "1.1"})
	if _, err := tr.TranslateSum(map[string]Decimal{"GBP": "1"}, "USD"); err == nil {
		t.Fatal("a currency without a rate must not be translated")
	}
	var none *CashTranslation
	if _, err := none.TranslateExact("EUR", "USD", "1"); err == nil {
		t.Fatal("a nil translation translates nothing")
	}
	if got, err := none.TranslateSum(map[string]Decimal{"USD": "2.5"}, "USD"); err != nil || got != "2.5" {
		t.Fatalf("nil translation, reporting currency: %q %v", got, err)
	}
}

func TestCashTranslation_CurrenciesAndPartial(t *testing.T) {
	tr := tr08Translation(2, map[string]string{"JPY": "0.0067", "EUR": "1.1"})
	if got := fmt.Sprint(tr.Currencies("USD")); got != "[USD EUR JPY]" {
		t.Fatalf("currencies %s", got)
	}
	var none *CashTranslation
	if got := fmt.Sprint(none.Currencies("USD")); got != "[USD]" || none.Partial() {
		t.Fatalf("nil: %s %v", got, none.Partial())
	}
	if tr.Partial() {
		t.Fatal("no exclusions is complete")
	}
	tr.Exclusions = []TranslationExclusion{{Currency: "GBP", Reason: TranslationRateMissing}}
	if !tr.Partial() {
		t.Fatal("an exclusion makes it partial")
	}
}
