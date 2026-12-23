package handler_test

// Tracker TR-08 (directive ZS-FIN-CTO-002 T11): a cash position counts every active account, other currencies
// translated at REF-03's direct SPOT rate; what cannot be translated is excluded, listed and makes the position partial.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
)

// calcRecorder keeps the calculation the handler hands the store.
type calcRecorder struct {
	*mockStore
	calc *domain.CashPositionCalculation
}

func (c *calcRecorder) CreateCashPositionSnapshot(ctx context.Context, p domain.CalculateCashPositionParams, calc domain.CashPositionCalculation) (*domain.CashPositionSnapshot, error) {
	c.calc = &calc
	return c.mockStore.CreateCashPositionSnapshot(ctx, p, calc)
}

// fxFlows answers pending flows per currency and records which currencies were asked.
type fxFlows struct {
	mockClients
	ap, payroll, tax map[string]domain.Decimal
	asked            []string
}

func (f *fxFlows) GetPendingAPCommitments(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, error) {
	f.asked = append(f.asked, currencyCode)
	return f.ap[currencyCode].OrZero(), nil
}

func (f *fxFlows) GetOutstandingObligations(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, domain.Decimal, error) {
	return f.payroll[currencyCode].OrZero(), f.tax[currencyCode].OrZero(), nil
}

// spotRates is REF-03 for the tests: a rate per base currency (quote is the reporting currency), or an error.
type spotRates struct {
	rates map[string]string
	errs  map[string]error
	asked []string
}

func (s *spotRates) SpotRate(_ context.Context, tenantID, base, quote string) (*domain.TranslationRate, error) {
	s.asked = append(s.asked, base+"/"+quote)
	if err := s.errs[base]; err != nil {
		return nil, err
	}
	r, ok := s.rates[base]
	if !ok {
		return nil, fmt.Errorf("%w: none", domain.ErrFXRateNotFound)
	}
	return &domain.TranslationRate{RateID: "ref03:obs-" + base, Source: "REF-03", RateType: "SPOT", Base: base, Quote: quote,
		Rate: domain.Decimal(r), MarketDate: time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)}, nil
}

func tr08Account(s *mockStore, id, currency, balance string) {
	s.bankAccounts[id] = &domain.BankAccount{BankAccountID: id, TenantID: "tenant-abc", LegalEntityID: "ent-1", AccountName: "acct " + id,
		CurrencyCode: currency, AccountStatus: domain.BankAccountActive}
	if balance != "" {
		s.cashBalances[id] = &domain.CashBalance{BankAccountID: id, AvailableBalance: domain.Decimal(balance), LedgerBalance: domain.Decimal(balance), AsOfTimestamp: time.Now().UTC()}
	}
}

func tr08Router(st handler.Store, c handler.Clients, cur handler.CurrencyClient, rates handler.CashTranslationRates) chi.Router {
	h := newTestHandler(st, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), cur)
	if rates != nil {
		h.WithCashTranslationRates(rates)
	}
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func tr08Calculate(t *testing.T, r chi.Router) (int, domain.CashPositionSnapshot, string) {
	t.Helper()
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/cash-position/calculate",
		map[string]string{"legal_entity_id": "ent-1", "reporting_currency": "USD"}, "analyst-1")
	var snap domain.CashPositionSnapshot
	_ = json.Unmarshal(rr.Body.Bytes(), &snap)
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &e)
	return rr.Code, snap, e.Error
}

func tr08Line(t *testing.T, lines []domain.CashPositionAccountLine, id string) domain.CashPositionAccountLine {
	t.Helper()
	for _, l := range lines {
		if l.BankAccountID == id {
			return l
		}
	}
	t.Fatalf("no line %s in %+v", id, lines)
	return domain.CashPositionAccountLine{}
}

// USD reporting over USD, EUR and JPY accounts: each translated at its own direct rate, exactly, the total rounded
// once; every line names the rate it used; native totals are kept; pending flows of every counted currency are
// translated too.
func TestTR08_EveryCurrencyIsTranslatedAtItsSpotRate(t *testing.T) {
	s := newMockStore()
	tr08Account(s, "usd", "USD", "100.10")
	tr08Account(s, "eur", "EUR", "200.005")
	tr08Account(s, "jpy", "JPY", "1000")
	st := &calcRecorder{mockStore: s}
	flows := &fxFlows{ap: map[string]domain.Decimal{"USD": "10", "EUR": "10"}, tax: map[string]domain.Decimal{"JPY": "150"}}
	rates := &spotRates{rates: map[string]string{"EUR": "1.0850", "JPY": "0.0067"}}
	code, snap, e := tr08Calculate(t, tr08Router(st, flows, realISOMinorUnits(), rates))
	if code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", code, e)
	}
	c := st.calc
	// 100.10 + 200.005*1.085 (217.005425) + 1000*0.0067 (6.7) = 323.805425 -> 323.81
	if c.BankBalance != "323.81" {
		t.Fatalf("bank balance %s, want 323.81 (the exact sum rounded once)", c.BankBalance)
	}
	if eur := tr08Line(t, c.AccountBreakdown, "eur"); eur.Currency != "EUR" || eur.Balance != "200.005" || eur.Translation == nil ||
		eur.Translation.TranslatedBalance != "217.01" || eur.Translation.Rate != "1.0850" || eur.Translation.RateID != "ref03:obs-EUR" ||
		eur.Translation.Base != "EUR" || eur.Translation.Quote != "USD" || eur.Translation.RateType != "SPOT" || eur.Translation.Source != "REF-03" {
		t.Fatalf("EUR line %+v %+v", eur, eur.Translation)
	}
	if usd := tr08Line(t, c.AccountBreakdown, "usd"); usd.Currency != "USD" || usd.Translation != nil {
		t.Fatalf("a reporting-currency line is not translated: %+v", usd)
	}
	if c.Translation.NativeBankTotals["EUR"] != "200.005" || c.Translation.NativeBankTotals["JPY"] != "1000" || c.Translation.NativeBankTotals["USD"] != "100.1" {
		t.Fatalf("native totals %v", c.Translation.NativeBankTotals)
	}
	if c.Translation.Partial() || c.Translation.RoundingResidual != "0" || c.FXRateVersion != domain.CashTranslationPolicyVersion {
		t.Fatalf("translation %+v fx %q", c.Translation, c.FXRateVersion)
	}
	// AP 10 USD + 10 EUR * 1.085 = 20.85; tax 150 JPY * 0.0067 = 1.005 -> 1.01 (half away from zero).
	if c.PendingAPCommitments != "20.85" || c.TaxLiabilities != "1.01" || c.PayrollObligations != "0" {
		t.Fatalf("flows ap %s tax %s payroll %s", c.PendingAPCommitments, c.TaxLiabilities, c.PayrollObligations)
	}
	sort.Strings(flows.asked)
	if fmt.Sprint(flows.asked) != "[EUR JPY USD]" {
		t.Fatalf("flows asked for %v", flows.asked)
	}
	if snap.BankBalance != "323.81" {
		t.Fatalf("response bank balance %s", snap.BankBalance)
	}
}

// The rounded lines need not add up to the rounded total: the difference is kept, not hidden.
func TestTR08_TheRoundingResidualIsExplicit(t *testing.T) {
	s := newMockStore()
	tr08Account(s, "e1", "EUR", "0.005")
	tr08Account(s, "e2", "EUR", "0.005")
	st := &calcRecorder{mockStore: s}
	code, _, e := tr08Calculate(t, tr08Router(st, &fxFlows{}, realISOMinorUnits(), &spotRates{rates: map[string]string{"EUR": "1"}}))
	if code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", code, e)
	}
	// Each line 0.005 -> 0.01 shown; the exact total 0.01 -> 0.01; residual -0.01.
	if st.calc.BankBalance != "0.01" || st.calc.Translation.RoundingResidual != "-0.01" {
		t.Fatalf("total %s residual %s", st.calc.BankBalance, st.calc.Translation.RoundingResidual)
	}
	// Negative balances round away from zero too.
	s2 := newMockStore()
	tr08Account(s2, "n", "EUR", "-0.005")
	st2 := &calcRecorder{mockStore: s2}
	tr08Calculate(t, tr08Router(st2, &fxFlows{}, realISOMinorUnits(), &spotRates{rates: map[string]string{"EUR": "1"}}))
	if st2.calc.BankBalance != "-0.01" {
		t.Fatalf("negative total %s, want -0.01", st2.calc.BankBalance)
	}
}

// What cannot be translated is excluded from every figure, listed with its reason, and the position is partial;
// its pending flows are not asked for. Native totals still show it.
func TestTR08_AnUntranslatableBalanceIsExcludedAndListed(t *testing.T) {
	cases := []struct {
		name   string
		rates  handler.CashTranslationRates
		reason string
	}{
		{"no rate", &spotRates{rates: map[string]string{"EUR": "1.1"}}, domain.TranslationRateMissing},
		{"invalid rate", &spotRates{rates: map[string]string{"EUR": "1.1"}, errs: map[string]error{"GBP": domain.ErrTranslationRateInvalid}}, domain.TranslationRateInvalid},
		{"source down", &spotRates{rates: map[string]string{"EUR": "1.1"}, errs: map[string]error{"GBP": errors.New("REF-03 exchange rates could not be read")}}, domain.TranslationRateUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newMockStore()
			tr08Account(s, "usd", "USD", "100")
			tr08Account(s, "eur", "EUR", "10")
			tr08Account(s, "gbp", "GBP", "50")
			st := &calcRecorder{mockStore: s}
			flows := &fxFlows{ap: map[string]domain.Decimal{"GBP": "5"}}
			code, _, e := tr08Calculate(t, tr08Router(st, flows, realISOMinorUnits(), tc.rates))
			if code != http.StatusCreated {
				t.Fatalf("calculate: %d %s", code, e)
			}
			c := st.calc
			if c.BankBalance != "111" || !c.Translation.Partial() || len(c.Translation.Exclusions) != 1 {
				t.Fatalf("bank %s exclusions %+v", c.BankBalance, c.Translation.Exclusions)
			}
			ex := c.Translation.Exclusions[0]
			if ex.BankAccountID != "gbp" || ex.Currency != "GBP" || ex.NativeBalance != "50" || ex.Reason != tc.reason || ex.Detail == "" {
				t.Fatalf("exclusion %+v, want gbp %s", ex, tc.reason)
			}
			for _, l := range c.AccountBreakdown {
				if l.BankAccountID == "gbp" {
					t.Fatal("an excluded balance is in the breakdown")
				}
			}
			for _, a := range flows.asked {
				if a == "GBP" {
					t.Fatal("an excluded currency's flows were counted")
				}
			}
			if c.PendingAPCommitments != "0" || c.Translation.NativeBankTotals["GBP"] != "50" {
				t.Fatalf("ap %s natives %v", c.PendingAPCommitments, c.Translation.NativeBankTotals)
			}
		})
	}
}

// Without an approved source (FX_RATE_SOURCE_MODE off) other currencies are excluded, without asking the currency
// registry for anything (nothing is rounded).
func TestTR08_WithoutARateSourceOtherCurrenciesAreExcluded(t *testing.T) {
	s := newMockStore()
	tr08Account(s, "usd", "USD", "100")
	tr08Account(s, "eur", "EUR", "10")
	st := &calcRecorder{mockStore: s}
	code, _, e := tr08Calculate(t, tr08Router(st, &fxFlows{}, &mockCurrency{err: errors.New("down")}, nil))
	if code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", code, e)
	}
	c := st.calc
	if c.BankBalance != "100" || len(c.Translation.Exclusions) != 1 || c.Translation.Exclusions[0].Reason != domain.TranslationRateSourceDisabled {
		t.Fatalf("bank %s exclusions %+v", c.BankBalance, c.Translation.Exclusions)
	}
}

// A position in the reporting currency alone is what it was: no rate, no registry call, exact figures, no policy.
func TestTR08_AReportingCurrencyPositionIsUnchanged(t *testing.T) {
	s := newMockStore()
	tr08Account(s, "usd", "USD", "100.123")
	st := &calcRecorder{mockStore: s}
	rates := &spotRates{}
	code, _, e := tr08Calculate(t, tr08Router(st, &fxFlows{ap: map[string]domain.Decimal{"USD": "0.001"}}, &mockCurrency{err: errors.New("down")}, rates))
	if code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", code, e)
	}
	c := st.calc
	if c.BankBalance != "100.123" || c.PendingAPCommitments != "0.001" || c.FXRateVersion != "" || c.Translation.Partial() || len(rates.asked) != 0 {
		t.Fatalf("calc %+v rates asked %v", c, rates.asked)
	}
}

// The minor units decide the rounding, so not knowing them refuses the calculation (fail closed), and a reporting
// currency more precise than the stored figures is refused.
func TestTR08_TheReportingCurrencysPrecisionIsRequired(t *testing.T) {
	for name, tc := range map[string]struct {
		cur  *mockCurrency
		code int
		err  string
	}{
		"registry down":   {&mockCurrency{err: errors.New("down")}, http.StatusServiceUnavailable, "currency_registry_unavailable"},
		"six minor units": {&mockCurrency{units: 6}, http.StatusUnprocessableEntity, "reporting_currency_too_precise"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr08Account(s, "usd", "USD", "100")
			tr08Account(s, "eur", "EUR", "10")
			code, _, e := tr08Calculate(t, tr08Router(s, &fxFlows{}, tc.cur, &spotRates{rates: map[string]string{"EUR": "1.1"}}))
			if code != tc.code || e != tc.err {
				t.Fatalf("calculate: %d %s, want %d %s", code, e, tc.code, tc.err)
			}
			if len(s.cashPositions) != 0 {
				t.Fatal("a position was written")
			}
		})
	}
}

// JPY as the reporting currency rounds to whole yen.
func TestTR08_ZeroDecimalReportingCurrency(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["usd"] = &domain.BankAccount{BankAccountID: "usd", TenantID: "tenant-abc", LegalEntityID: "ent-1", CurrencyCode: "USD", AccountStatus: domain.BankAccountActive}
	s.cashBalances["usd"] = &domain.CashBalance{BankAccountID: "usd", AvailableBalance: "10.55", LedgerBalance: "10.55", AsOfTimestamp: time.Now().UTC()}
	st := &calcRecorder{mockStore: s}
	r := tr08Router(st, &fxFlows{}, realISOMinorUnits(), &spotRates{rates: map[string]string{"USD": "150.5"}})
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/cash-position/calculate",
		map[string]string{"legal_entity_id": "ent-1", "reporting_currency": "JPY"}, "analyst-1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", rr.Code, rr.Body.String())
	}
	// 10.55 * 150.5 = 1587.775 -> 1588
	if st.calc.BankBalance != "1588" {
		t.Fatalf("JPY total %s, want 1588", st.calc.BankBalance)
	}
}

// A partial position says so in its response and is refused publication with its own code; a complete translated
// position publishes.
func TestTR08_APartialPositionIsShownAndCannotBePublished(t *testing.T) {
	s := newMockStore()
	tr08Account(s, "usd", "USD", "100")
	tr08Account(s, "gbp", "GBP", "50")
	r := tr08Router(s, &fxFlows{}, realISOMinorUnits(), &spotRates{})
	code, snap, e := tr08Calculate(t, r)
	if code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", code, e)
	}
	if !snap.TranslationPartial || len(snap.TranslationExclusions) != 1 || snap.TranslationExclusions[0].Reason != domain.TranslationRateMissing ||
		snap.TranslationPolicyVersion != domain.CashTranslationPolicyVersion || snap.NativeBankTotals["GBP"] != "50" {
		t.Fatalf("response %+v", snap)
	}
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/cash-position/"+snap.SnapshotID+"/publish", nil, "analyst-1")
	if rr.Code != http.StatusConflict || !json.Valid(rr.Body.Bytes()) || !bytesContain(rr.Body.Bytes(), `"translation_partial"`) {
		t.Fatalf("publish partial: %d %s", rr.Code, rr.Body.String())
	}

	s2 := newMockStore()
	tr08Account(s2, "usd", "USD", "100")
	tr08Account(s2, "gbp", "GBP", "50")
	r2 := tr08Router(s2, &fxFlows{}, realISOMinorUnits(), &spotRates{rates: map[string]string{"GBP": "1.25"}})
	code, snap, e = tr08Calculate(t, r2)
	if code != http.StatusCreated || snap.TranslationPartial || snap.BankBalance != "162.5" {
		t.Fatalf("calculate complete: %d %s %+v", code, e, snap)
	}
	rr = doTransferJSONRequest(t, r2, http.MethodPost, "/v1/treasury/cash-position/"+snap.SnapshotID+"/publish", nil, "analyst-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("publish complete: %d %s", rr.Code, rr.Body.String())
	}
}

func bytesContain(b []byte, s string) bool { return strings.Contains(string(b), s) }
