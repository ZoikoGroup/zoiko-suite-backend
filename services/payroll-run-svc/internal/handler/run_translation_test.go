package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/fxrates"
)

type trStore struct {
	run   *domain.PayrollRun
	slips []domain.PaySlip
}

func (s trStore) GetPayrollRun(context.Context, string) (*domain.PayrollRun, error) {
	return s.run, nil
}
func (s trStore) GetPaySlipsByRun(context.Context, string) ([]domain.PaySlip, error) {
	return s.slips, nil
}

type trAuthz struct{}

func (trAuthz) CheckAllowed(context.Context, string, string, string) error { return nil }

type trRates struct {
	rate *domain.FXRate
	err  error
	got  fxrates.Query
}

func (t *trRates) Explain(_ context.Context, _, _, _, _ string, q fxrates.Query) (*domain.FXRate, error) {
	t.got = q
	return t.rate, t.err
}

const trRun = "11111111-1111-4111-8111-111111111111"

func trGet(t *testing.T, st trStore, rates RateReader, p domain.FXPolicy) domain.RunTranslation {
	t.Helper()
	r := chi.NewRouter()
	RegisterRunTranslationRoutes(r, NewRunTranslation(st, trAuthz{}, rates, p, zap.NewNop()))
	req := httptest.NewRequest(http.MethodGet, "/v1/payroll/runs/"+trRun+"/translation", nil)
	req.Header.Set("X-Principal-Id", "p1")
	req.Header.Set("X-Tenant-Id", "t1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var out domain.RunTranslation
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func trRunRow(cur string) trStore {
	c := cur
	return trStore{run: &domain.PayrollRun{RunID: trRun, LegalEntityID: "le", PayDate: "2026-12-28", PayPeriodEnd: "2026-12-31", PayPeriodStart: "2026-12-01",
		TotalGrossPay: 1000, TotalNetPay: 800.5, TotalTaxDeductions: 150, TotalOtherDeductions: 49.5, PaymentCurrency: &c},
		slips: []domain.PaySlip{{Currency: cur}}}
}

// DEMO policy: values are test inputs, not a recommendation.
var trPolicy = domain.FXPolicy{ReportingCurrency: "USD", RateType: "CLOSING", DateBasis: "PAY_DATE"}

func okRate() *domain.FXRate {
	return &domain.FXRate{BaseCurrency: "GBP", QuoteCurrency: "USD", RateType: "CLOSING", MarketDate: "2026-12-28", Rate: "1.2345", Method: "DIRECT",
		Components: []domain.FXComponent{{ObservationID: "o1", Rate: "1.2345", Direction: "DIRECT", SourceID: "s1", SetID: "set1", SetVersion: 1, MarketDate: "2026-12-28"}}}
}

func TestTranslationNotConfiguredNamesWhatIsMissing(t *testing.T) {
	rates := &trRates{}
	out := trGet(t, trRunRow("GBP"), rates, domain.FXPolicy{})
	if out.Status != domain.TranslationNotConfigured || out.Translated != nil {
		t.Fatalf("got %+v", out)
	}
	if rates.got.Base != "" {
		t.Fatal("must not ask for a rate without a policy")
	}
	if out.Local.Net != "800.50" {
		t.Fatalf("local amounts must stay: %+v", out.Local)
	}
}

func TestTranslationExactProductAndEvidence(t *testing.T) {
	rates := &trRates{rate: okRate()}
	out := trGet(t, trRunRow("GBP"), rates, trPolicy)
	if out.Status != domain.TranslationTranslated || out.Translated == nil || out.Rate == nil {
		t.Fatalf("got %+v", out)
	}
	if out.Translated.Gross != "1234.5" || out.Translated.Net != "988.21725" {
		t.Fatalf("not the exact product: %+v", out.Translated)
	}
	if out.Local.Gross != "1000.00" || out.ValuationDate != "2026-12-28" || !out.PresentationOnly {
		t.Fatalf("local must stay beside it: %+v", out)
	}
	if rates.got.MarketDate != "2026-12-28" || rates.got.RateType != "CLOSING" || rates.got.Base != "GBP" || rates.got.Quote != "USD" {
		t.Fatalf("asked %+v", rates.got)
	}
}

func TestTranslationDateBasisChoosesTheDate(t *testing.T) {
	rates := &trRates{rate: okRate()}
	p := trPolicy
	p.DateBasis = "PERIOD_END"
	_ = trGet(t, trRunRow("GBP"), rates, p)
	if rates.got.MarketDate != "2026-12-31" {
		t.Fatalf("asked %+v", rates.got)
	}
}

func TestTranslationNeverGuessesARate(t *testing.T) {
	for name, err := range map[string]error{"missing": fxrates.ErrRateMissing, "refused": fxrates.ErrForbidden, "down": fxrates.ErrUnavailable} {
		out := trGet(t, trRunRow("GBP"), &trRates{err: err}, trPolicy)
		if out.Translated != nil || out.Rate != nil {
			t.Fatalf("%s: translated without a rate: %+v", name, out)
		}
	}
	if s := trGet(t, trRunRow("GBP"), &trRates{err: fxrates.ErrRateMissing}, trPolicy).Status; s != domain.TranslationRateMissing {
		t.Fatal(s)
	}
}

func TestTranslationMixedAndSameCurrency(t *testing.T) {
	st := trRunRow("GBP")
	st.slips = append(st.slips, domain.PaySlip{Currency: "EUR"})
	if s := trGet(t, st, &trRates{rate: okRate()}, trPolicy).Status; s != domain.TranslationMixedCurrency {
		t.Fatal(s)
	}
	same := trGet(t, trRunRow("USD"), &trRates{err: fxrates.ErrUnavailable}, trPolicy)
	if same.Status != domain.TranslationSameCurrency || same.Rate != nil {
		t.Fatalf("%+v", same)
	}
}

func TestTranslationInvalidPolicyAndUnknownCurrency(t *testing.T) {
	p := trPolicy
	p.RateType = "WHATEVER"
	if s := trGet(t, trRunRow("GBP"), &trRates{}, p).Status; s != domain.TranslationPolicyInvalid {
		t.Fatal(s)
	}
	st := trRunRow("GBP")
	st.run.PaymentCurrency = nil
	if s := trGet(t, st, &trRates{}, trPolicy).Status; s != domain.TranslationLocalCurrencyUnknown {
		t.Fatal(s)
	}
}

func TestExactDecimalNoRounding(t *testing.T) {
	a := domain.RunAmounts{Gross: "0.01", Net: "100.00", TaxDeductions: "0.00", OtherDeductions: "3.33"}
	got, err := domain.TranslateAmounts(a, "0.000000000000000001")
	if err != nil || got.Gross != "0.00000000000000000001" || got.TaxDeductions != "0" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := domain.TranslateAmounts(a, "-1"); err == nil {
		t.Fatal("a non-positive rate must be refused")
	}
}
