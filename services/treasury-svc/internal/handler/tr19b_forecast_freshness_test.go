package handler_test

// TR-19b (treasury A11 / B32): GET /forecasts starts every horizon from the
// current bank balance, so it carries the same freshness rule as the cash
// position and effective cash. An ACTIVE account with no balance makes the
// starting cash partial, and a balance older than
// domain.BankBalanceStalenessThreshold is not current. Both are flagged,
// never hidden (BNK-08: "never silently carry forward old bank balance as
// current"; "cannot hide stale/partial sources").

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// tr19bForecast is decoded field by field so the test reads the wire
// names a caller sees, not the Go struct.
type tr19bForecast struct {
	CurrentCashBalance domain.Decimal `json:"current_cash_balance"`
	HasStaleComponent  *bool          `json:"has_stale_component"`
	Components         []struct {
		Component                 string    `json:"component"`
		AsOfTimestamp             time.Time `json:"as_of_timestamp"`
		StalenessThresholdSeconds int       `json:"staleness_threshold_seconds"`
		IsStale                   bool      `json:"is_stale"`
	} `json:"components"`
	Forecast7Day struct {
		ForecastedBalance domain.Decimal `json:"forecasted_balance"`
	} `json:"forecast_7_day"`
}

func tr19bAccount(s *mockStore, id, entity, ccy, status string) {
	s.bankAccounts[id] = &domain.BankAccount{BankAccountID: id, TenantID: "tenant-abc", LegalEntityID: entity, CurrencyCode: ccy, AccountStatus: status}
}

func tr19bBalance(s *mockStore, id, amount string, asOf time.Time) {
	s.cashBalances[id] = &domain.CashBalance{BalanceID: "bal-" + id, BankAccountID: id, AvailableBalance: domain.Decimal(amount), AsOfTimestamp: asOf}
}

func tr19bGet(t *testing.T, s *mockStore, c *mockClients) (*httptest.ResponseRecorder, tr19bForecast) {
	t.Helper()
	if c == nil {
		c = &mockClients{}
	}
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/forecasts?legal_entity_id=ent-123&currency_code=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	var out tr19bForecast
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v (%s)", err, rr.Body.String())
		}
	}
	return rr, out
}

func tr19bBankComponent(t *testing.T, f tr19bForecast) (asOf time.Time, threshold int, stale bool) {
	t.Helper()
	for _, c := range f.Components {
		if c.Component == "current_bank_balance" {
			return c.AsOfTimestamp, c.StalenessThresholdSeconds, c.IsStale
		}
	}
	t.Fatalf("no current_bank_balance component in %+v", f.Components)
	return
}

func tr19bWantStale(t *testing.T, f tr19bForecast, want bool) {
	t.Helper()
	if f.HasStaleComponent == nil {
		t.Fatal("the forecast does not say whether its starting cash is current (has_stale_component missing)")
	}
	if *f.HasStaleComponent != want {
		t.Fatalf("has_stale_component = %v, want %v", *f.HasStaleComponent, want)
	}
	if _, _, stale := tr19bBankComponent(t, f); stale != want {
		t.Fatalf("current_bank_balance is_stale = %v, want %v", stale, want)
	}
}

func TestTR19b_FreshBalancesAreCurrent(t *testing.T) {
	s := newMockStore()
	now := time.Now().UTC()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bAccount(s, "acct-2", "ent-123", "USD", domain.BankAccountActive)
	older := now.Add(-2 * time.Hour)
	tr19bBalance(s, "acct-1", "100.25", now.Add(-time.Minute))
	tr19bBalance(s, "acct-2", "250", older)

	rr, f := tr19bGet(t, s, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if f.CurrentCashBalance != "350.25" {
		t.Fatalf("current cash %s, want 350.25", f.CurrentCashBalance)
	}
	tr19bWantStale(t, f, false)
	asOf, threshold, _ := tr19bBankComponent(t, f)
	// The figure is only as fresh as its oldest balance.
	if !asOf.Equal(older) {
		t.Fatalf("bank balance as-of %s, want the oldest balance's %s", asOf, older)
	}
	if threshold != int(domain.BankBalanceStalenessThreshold.Seconds()) {
		t.Fatalf("threshold %d s, want %v", threshold, domain.BankBalanceStalenessThreshold)
	}
}

// An ACTIVE account with no balance at all is left out of the sum and the
// figure says it is partial; before, it was left out silently.
func TestTR19b_AccountWithNoBalanceMakesTheForecastPartial(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bAccount(s, "acct-2", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", time.Now().UTC())

	rr, f := tr19bGet(t, s, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if f.CurrentCashBalance != "100" {
		t.Fatalf("current cash %s, want 100 (only the balance that exists)", f.CurrentCashBalance)
	}
	tr19bWantStale(t, f, true)
}

// Every ACTIVE account without a balance: nothing to sum, and the zero is
// flagged rather than shown as a real zero.
func TestTR19b_NoBalanceAtAllIsNotAZeroPosition(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)

	rr, f := tr19bGet(t, s, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if f.CurrentCashBalance != "0" {
		t.Fatalf("current cash %s, want 0", f.CurrentCashBalance)
	}
	tr19bWantStale(t, f, true)
}

// The 24h threshold, both sides of it.
func TestTR19b_BalanceAgeAgainstTheThreshold(t *testing.T) {
	for _, c := range []struct {
		name  string
		age   time.Duration
		stale bool
	}{
		{"an hour inside", domain.BankBalanceStalenessThreshold - time.Hour, false},
		{"an hour past", domain.BankBalanceStalenessThreshold + time.Hour, true},
		{"a week old", 7 * 24 * time.Hour, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newMockStore()
			tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
			tr19bBalance(s, "acct-1", "100", time.Now().UTC().Add(-c.age))
			rr, f := tr19bGet(t, s, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
			}
			// A stale balance is still real data: shown, and labelled.
			if f.CurrentCashBalance != "100" {
				t.Fatalf("current cash %s, want 100", f.CurrentCashBalance)
			}
			tr19bWantStale(t, f, c.stale)
		})
	}
}

// One stale balance among fresh ones makes the whole starting cash stale.
func TestTR19b_OneStaleBalanceMakesTheFigureStale(t *testing.T) {
	s := newMockStore()
	now := time.Now().UTC()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bAccount(s, "acct-2", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", now)
	tr19bBalance(s, "acct-2", "50", now.Add(-48*time.Hour))

	_, f := tr19bGet(t, s, nil)
	if f.CurrentCashBalance != "150" {
		t.Fatalf("current cash %s, want 150", f.CurrentCashBalance)
	}
	tr19bWantStale(t, f, true)
}

// Only ACTIVE accounts of this entity in this currency count, both for the
// sum and for the partial check: a suspended account, another currency or
// another entity without a balance does not make the figure partial.
func TestTR19b_OnlyActiveAccountsOfThisEntityAndCurrencyCount(t *testing.T) {
	s := newMockStore()
	now := time.Now().UTC()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", now)
	tr19bAccount(s, "suspended", "ent-123", "USD", domain.BankAccountSuspended)
	tr19bBalance(s, "suspended", "900", now)
	tr19bAccount(s, "suspended-empty", "ent-123", "USD", domain.BankAccountSuspended)
	tr19bAccount(s, "pending", "ent-123", "USD", domain.BankAccountPendingVerification)
	tr19bAccount(s, "eur", "ent-123", "EUR", domain.BankAccountActive)
	tr19bAccount(s, "other-entity", "ent-999", "USD", domain.BankAccountActive)
	tr19bAccount(s, "stale-other-entity", "ent-999", "USD", domain.BankAccountActive)
	tr19bBalance(s, "stale-other-entity", "5", now.Add(-72*time.Hour))

	rr, f := tr19bGet(t, s, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if f.CurrentCashBalance != "100" {
		t.Fatalf("current cash %s, want 100", f.CurrentCashBalance)
	}
	tr19bWantStale(t, f, false)
}

// The horizons still start from the balances that exist.
func TestTR19b_HorizonsStartFromThePresentBalances(t *testing.T) {
	s := newMockStore()
	now := time.Now().UTC()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bAccount(s, "acct-2", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", now)
	c := &mockClients{
		inflowsData:  []domain.ExpectedCashFlow{{Amount: "40.5", DueDate: now.AddDate(0, 0, 3), Category: "RECEIVABLE"}},
		outflowsData: []domain.ExpectedCashFlow{{Amount: "10", DueDate: now.AddDate(0, 0, 2), Category: "PAYABLE"}},
	}
	_, f := tr19bGet(t, s, c)
	if f.Forecast7Day.ForecastedBalance != "130.5" {
		t.Fatalf("7-day forecast %s, want 130.5", f.Forecast7Day.ForecastedBalance)
	}
	tr19bWantStale(t, f, true)
}

// The expected cash flows are a live read, so they are as of now and never
// stale; only the bank balance carries staleness.
func TestTR19b_CashFlowsAreALiveComponent(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", time.Now().UTC())
	before := time.Now().UTC()
	_, f := tr19bGet(t, s, nil)
	for _, c := range f.Components {
		if c.Component == "expected_cash_flows" {
			if c.IsStale || c.StalenessThresholdSeconds != 0 || c.AsOfTimestamp.Before(before.Add(-time.Second)) {
				t.Fatalf("expected_cash_flows component %+v, want live (as of now, not stale)", c)
			}
			return
		}
	}
	t.Fatalf("no expected_cash_flows component in %+v", f.Components)
}

// A balance read that fails is refused, not summed as zero.
func TestTR19b_BalanceReadFailureFailsClosed(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	s.balErr = errors.New("connection reset")
	rr, _ := tr19bGet(t, s, nil)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "store_error") {
		t.Fatalf("want 503 store_error, got %d %s", rr.Code, rr.Body.String())
	}
}

// An account list that fails is refused too.
func TestTR19b_AccountListFailureFailsClosed(t *testing.T) {
	s := newMockStore()
	s.listErr = errors.New("connection reset")
	rr, _ := tr19bGet(t, s, nil)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "store_error") {
		t.Fatalf("want 503 store_error, got %d %s", rr.Code, rr.Body.String())
	}
}

// An entity with no ACTIVE account in the currency has a true zero: nothing
// is missing, so nothing is flagged.
func TestTR19b_NoAccountsIsATrueZero(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "eur", "ent-123", "EUR", domain.BankAccountActive)
	rr, f := tr19bGet(t, s, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if f.CurrentCashBalance != "0" {
		t.Fatalf("current cash %s, want 0", f.CurrentCashBalance)
	}
	tr19bWantStale(t, f, false)
}

// A stored amount that is not a decimal is an error, not a zero.
func TestTR19b_CorruptStoredAmountIsRefused(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "not-a-number", time.Now().UTC())
	rr, _ := tr19bGet(t, s, nil)
	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "invalid_amount") {
		t.Fatalf("want 500 invalid_amount, got %d %s", rr.Code, rr.Body.String())
	}
}

// A future-dated balance among fresh ones is not the oldest, and still
// makes the starting cash not current (ZS-TR-CTO-001 T7).
func TestTR19b_FutureDatedBalanceMakesTheFigureStale(t *testing.T) {
	s := newMockStore()
	now := time.Now().UTC()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bAccount(s, "acct-2", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", now.Add(-time.Hour))
	tr19bBalance(s, "acct-2", "50", now.Add(time.Hour))
	_, f := tr19bGet(t, s, nil)
	tr19bWantStale(t, f, true)
}
