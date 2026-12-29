package handler_test

// TR-19c (treasury A11 / B33): GET /positions lists each account's latest
// balance. It must not hide stale or partial sources (BNK-08): an ACTIVE
// account with no balance is listed as MISSING instead of being left out,
// and a balance older than domain.BankBalanceStalenessThreshold says it is
// STALE instead of looking current.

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

func tr19cGet(t *testing.T, s *mockStore) (*httptest.ResponseRecorder, map[string]map[string]any) {
	t.Helper()
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/positions?legal_entity_id=ent-123", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	rows := map[string]map[string]any{}
	if rr.Code == http.StatusOK {
		var list []map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
			t.Fatalf("decode: %v (%s)", err, rr.Body.String())
		}
		for _, row := range list {
			id, _ := row["bank_account_id"].(string)
			if _, dup := rows[id]; dup {
				t.Fatalf("account %s listed twice: %s", id, rr.Body.String())
			}
			rows[id] = row
		}
	}
	return rr, rows
}

func tr19cRow(t *testing.T, rows map[string]map[string]any, id string) map[string]any {
	t.Helper()
	row, ok := rows[id]
	if !ok {
		t.Fatalf("account %s is not listed; rows: %v", id, rows)
	}
	return row
}

func tr19cWant(t *testing.T, row map[string]any, status string, stale bool) {
	t.Helper()
	if row["balance_status"] != status {
		t.Fatalf("%v: balance_status = %v, want %s", row["bank_account_id"], row["balance_status"], status)
	}
	if row["is_stale"] != stale {
		t.Fatalf("%v: is_stale = %v, want %v", row["bank_account_id"], row["is_stale"], stale)
	}
	if row["staleness_threshold_seconds"] != float64(domain.BankBalanceStalenessThreshold.Seconds()) {
		t.Fatalf("%v: staleness_threshold_seconds = %v, want %v", row["bank_account_id"], row["staleness_threshold_seconds"], domain.BankBalanceStalenessThreshold.Seconds())
	}
}

func TestTR19c_FreshBalanceIsCurrent(t *testing.T) {
	s := newMockStore()
	asOf := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", LedgerBalance: "120.5", AvailableBalance: "100.25", AsOfTimestamp: asOf}

	rr, rows := tr19cGet(t, s)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	row := tr19cRow(t, rows, "acct-1")
	tr19cWant(t, row, "CURRENT", false)
	// The existing fields keep their shape: amounts are numbers, the
	// as-of time a timestamp string.
	if row["available_balance"] != 100.25 || row["ledger_balance"] != 120.5 || row["currency_code"] != "USD" {
		t.Fatalf("amounts changed: %v", row)
	}
	if got, _ := time.Parse(time.RFC3339Nano, row["as_of_timestamp"].(string)); !got.Equal(asOf) {
		t.Fatalf("as_of_timestamp %v, want %s", row["as_of_timestamp"], asOf)
	}
}

// A balance past the threshold is still shown, and says it is stale.
func TestTR19c_BalanceAgeAgainstTheThreshold(t *testing.T) {
	for _, c := range []struct {
		name   string
		age    time.Duration
		status string
		stale  bool
	}{
		{"an hour inside", domain.BankBalanceStalenessThreshold - time.Hour, "CURRENT", false},
		{"an hour past", domain.BankBalanceStalenessThreshold + time.Hour, "STALE", true},
		{"a month old", 30 * 24 * time.Hour, "STALE", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newMockStore()
			tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
			tr19bBalance(s, "acct-1", "100", time.Now().UTC().Add(-c.age))
			_, rows := tr19cGet(t, s)
			row := tr19cRow(t, rows, "acct-1")
			tr19cWant(t, row, c.status, c.stale)
			if row["available_balance"] != float64(100) {
				t.Fatalf("available_balance %v, want 100 (stale data is shown, labelled)", row["available_balance"])
			}
		})
	}
}

// An ACTIVE account with no balance is listed as MISSING, with no amount
// and no as-of time, instead of being left out.
func TestTR19c_ActiveAccountWithNoBalanceIsListedAsMissing(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", time.Now().UTC())
	tr19bAccount(s, "acct-2", "ent-123", "EUR", domain.BankAccountActive)
	s.bankAccounts["acct-2"].AccountName = "Payroll EUR"

	rr, rows := tr19cGet(t, s)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if len(rows) != 2 {
		t.Fatalf("%d rows, want 2: %s", len(rows), rr.Body.String())
	}
	tr19cWant(t, tr19cRow(t, rows, "acct-1"), "CURRENT", false)
	missing := tr19cRow(t, rows, "acct-2")
	tr19cWant(t, missing, "MISSING", true)
	for _, k := range []string{"available_balance", "ledger_balance", "as_of_timestamp"} {
		v, present := missing[k]
		if !present || v != nil {
			t.Fatalf("missing account %s = %v (present %v), want null — never a zero balance", k, v, present)
		}
	}
	if missing["account_name"] != "Payroll EUR" || missing["currency_code"] != "EUR" {
		t.Fatalf("missing row does not identify its account: %v", missing)
	}
}

// Only ACTIVE accounts are expected to report a balance. A draft, pending,
// suspended or closed account with no balance is not missing; one that
// has a balance is still listed (as before), with its age verdict.
func TestTR19c_OnlyActiveAccountsCanBeMissing(t *testing.T) {
	s := newMockStore()
	for _, st := range []string{domain.BankAccountDraft, domain.BankAccountPendingVerification, domain.BankAccountSuspended, domain.BankAccountClosed} {
		tr19bAccount(s, "empty-"+st, "ent-123", "USD", st)
	}
	tr19bAccount(s, "suspended-old", "ent-123", "USD", domain.BankAccountSuspended)
	tr19bBalance(s, "suspended-old", "75", time.Now().UTC().Add(-72*time.Hour))

	rr, rows := tr19cGet(t, s)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if len(rows) != 1 {
		t.Fatalf("%d rows, want only the suspended account's balance: %s", len(rows), rr.Body.String())
	}
	tr19cWant(t, tr19cRow(t, rows, "suspended-old"), "STALE", true)
}

// Another entity's accounts are neither listed nor counted as missing.
func TestTR19c_OtherEntityIsNotListed(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", time.Now().UTC())
	tr19bAccount(s, "theirs", "ent-999", "USD", domain.BankAccountActive)
	tr19bAccount(s, "theirs-funded", "ent-999", "USD", domain.BankAccountActive)
	tr19bBalance(s, "theirs-funded", "5", time.Now().UTC())

	_, rows := tr19cGet(t, s)
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1: %v", len(rows), rows)
	}
	tr19cRow(t, rows, "acct-1")
}

// No accounts: an empty list, never null.
func TestTR19c_NoAccountsIsAnEmptyList(t *testing.T) {
	rr, _ := tr19cGet(t, newMockStore())
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Fatalf("want 200 [], got %d %s", rr.Code, rr.Body.String())
	}
}

func TestTR19c_StoreFailuresFailClosed(t *testing.T) {
	for name, set := range map[string]func(*mockStore){
		"account list": func(s *mockStore) { s.listErr = errors.New("connection reset") },
		"balances":     func(s *mockStore) { s.balErr = errors.New("connection reset") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
			set(s)
			rr, _ := tr19cGet(t, s)
			if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "store_error") {
				t.Fatalf("want 503 store_error, got %d %s", rr.Code, rr.Body.String())
			}
		})
	}
}

// A balance dated in the future is never current (ZS-TR-CTO-001 T7): it is
// listed, labelled UNCERTAIN.
func TestTR19c_FutureDatedBalanceIsUncertain(t *testing.T) {
	s := newMockStore()
	tr19bAccount(s, "acct-1", "ent-123", "USD", domain.BankAccountActive)
	tr19bBalance(s, "acct-1", "100", time.Now().UTC().Add(time.Hour))
	_, rows := tr19cGet(t, s)
	row := tr19cRow(t, rows, "acct-1")
	tr19cWant(t, row, "UNCERTAIN", true)
	if row["available_balance"] != float64(100) {
		t.Fatalf("available_balance %v, want 100 (shown, labelled)", row["available_balance"])
	}
}
