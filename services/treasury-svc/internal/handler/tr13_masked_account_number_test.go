package handler_test

// Tracker TR-13 (treasury A3): while tokenization is not enforced, the
// caller's masked account number is accepted only in the masked form, and a
// real number sent instead is masked here and dropped. BNK-01: "sensitive
// values are never exposed in ordinary list/log/search APIs".

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

func tr13Do(t *testing.T, s *mockStore, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-1")
	req.Header.Set("If-Match", `"v1"`) // TR-18: account commands name a version; ignored elsewhere
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr
}

func TestTR13_RegisterBankAccount_MaskedForm(t *testing.T) {
	cases := []struct {
		name, fields string
		wantCode     int
		wantMasked   string
	}{
		{"masked", `"masked_account_number":"****9876"`, http.StatusCreated, "****9876"},
		{"masked, surrounding spaces trimmed", `"masked_account_number":"  ****9876 "`, http.StatusCreated, "****9876"},
		{"no identifier at all", ``, http.StatusCreated, ""},
		{"real number in the masked field", `"masked_account_number":"12345678"`, http.StatusBadRequest, ""},
		{"five visible characters", `"masked_account_number":"****12345"`, http.StatusBadRequest, ""},
		{"another mask character", `"masked_account_number":"XXXX9876"`, http.StatusBadRequest, ""},
		{"real number sent as account_number", `"account_number":"GB29NWBK60161331926819"`, http.StatusCreated, "******************6819"},
		{"real number wins over a bad masked value", `"account_number":"12345678","masked_account_number":"12345678"`, http.StatusCreated, "****5678"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newMockStore()
			fields := tc.fields
			if fields != "" {
				fields = "," + fields
			}
			rr := tr13Do(t, s, http.MethodPost, "/v1/treasury/accounts",
				`{"legal_entity_id":"ent-123","account_name":"Ops","bank_identifier":"TESTBIC","currency_code":"USD"`+fields+`}`)
			if rr.Code != tc.wantCode {
				t.Fatalf("got %d, want %d: %s", rr.Code, tc.wantCode, rr.Body.String())
			}
			if tc.wantCode != http.StatusCreated {
				if !strings.Contains(rr.Body.String(), "account_number_not_masked") || len(s.bankAccounts) != 0 {
					t.Fatalf("want account_number_not_masked and nothing stored: %s, %d stored", rr.Body.String(), len(s.bankAccounts))
				}
				return
			}
			var acct domain.BankAccount
			_ = json.Unmarshal(rr.Body.Bytes(), &acct)
			if acct.MaskedAccountNumber != tc.wantMasked || s.bankAccounts[acct.BankAccountID].MaskedAccountNumber != tc.wantMasked {
				t.Fatalf("masked %q (stored %q), want %q", acct.MaskedAccountNumber, s.bankAccounts[acct.BankAccountID].MaskedAccountNumber, tc.wantMasked)
			}
			// The real number is never stored or returned while not tokenized.
			if strings.Contains(rr.Body.String(), "12345678") || strings.Contains(rr.Body.String(), "NWBK6016") || acct.AccountNumberToken != "" {
				t.Fatalf("real number in the response: %s", rr.Body.String())
			}
		})
	}
}

func TestTR13_RotateAccountIdentifierToken_MaskedForm(t *testing.T) {
	cases := []struct {
		name, body string
		wantCode   int
		wantMasked string
	}{
		{"masked", `{"new_masked_account_number":"****4321"}`, http.StatusOK, "****4321"},
		{"real number as new_account_number", `{"new_account_number":"87654321"}`, http.StatusOK, "****4321"},
		{"real number in the masked field", `{"new_masked_account_number":"87654321"}`, http.StatusBadRequest, "****9876"},
		{"neither", `{"new_masked_account_number":"  "}`, http.StatusBadRequest, "****9876"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newMockStore()
			s.bankAccounts["acct-1"] = &domain.BankAccount{
				BankAccountID: "acct-1", LegalEntityID: "ent-123", CurrencyCode: "USD",
				AccountStatus: domain.BankAccountActive, MaskedAccountNumber: "****9876", CreatedByPrincipalID: "usr-0",
			}
			rr := tr13Do(t, s, http.MethodPost, "/v1/treasury/accounts/acct-1/rotate-token", tc.body)
			if rr.Code != tc.wantCode {
				t.Fatalf("got %d, want %d: %s", rr.Code, tc.wantCode, rr.Body.String())
			}
			if got := s.bankAccounts["acct-1"].MaskedAccountNumber; got != tc.wantMasked {
				t.Fatalf("stored %q, want %q", got, tc.wantMasked)
			}
			if strings.Contains(rr.Body.String(), "87654321") {
				t.Fatalf("real number in the response: %s", rr.Body.String())
			}
		})
	}
}
