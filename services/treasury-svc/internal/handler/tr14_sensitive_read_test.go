package handler_test

// Tracker TR-14 (treasury A5): BNK-01 "sensitive identifier access requires
// purpose + step-up/JIT policy"; permission bank.account.sensitive.read;
// NFR "sensitive-data retrieval low volume and separately monitored". The
// account-number read needs a purpose, a sensitive-read decision (step-up,
// just-in-time session) and a recorded read before the number is returned.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/tokenization"
)

type tr14Vault struct{ detokenized int }

func (v *tr14Vault) Tokenize(context.Context, tokenization.Scope, string, string) (string, error) {
	return "tok", nil
}
func (v *tr14Vault) Detokenize(context.Context, tokenization.Scope, string) (string, error) {
	v.detokenized++
	return "GB29NWBK60161331926819", nil
}

// checkOnlyAuthz is an authorization client that can only answer a plain
// permission check.
type checkOnlyAuthz struct{}

func (checkOnlyAuthz) CheckAllowed(context.Context, string, string, string) error { return nil }

func tr14Read(t *testing.T, s *mockStore, az handler.AuthZClient, v *tr14Vault, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	h := newTestHandler(s, az, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency()).WithTokenization(v, true)
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/acct-1/account-number", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-reader")
	for k, val := range headers {
		req.Header.Set(k, val)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr
}

func tr14Store() *mockStore {
	s := newMockStore()
	s.bankAccounts["acct-1"] = &domain.BankAccount{
		BankAccountID: "acct-1", TenantID: "tenant-abc", LegalEntityID: "ent-123", CurrencyCode: "USD",
		AccountStatus: domain.BankAccountActive, MaskedAccountNumber: "****6819", AccountNumberToken: "tok",
	}
	return s
}

var tr14Headers = map[string]string{
	"X-Purpose-Context": " supplier payment check ", "X-Authn-Age-Seconds": "30",
	"X-Assurance-Level": "MFA", "X-Privileged-Session-Id": "jit-7", "X-Correlation-ID": "corr-9",
}

func TestTR14_AGrantedReadIsDecidedWithItsContextAndRecorded(t *testing.T) {
	s, az, v := tr14Store(), &mockAuthz{allowed: true}, &tr14Vault{}
	rr := tr14Read(t, s, az, v, tr14Headers)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "GB29NWBK60161331926819") {
		t.Fatalf("got %d %s", rr.Code, rr.Body.String())
	}
	c := az.sensitive
	if c == nil || c.ActionType != "BANK_ACCOUNT_SENSITIVE_READ" || c.LegalEntityID != "ent-123" || c.BankAccountID != "acct-1" ||
		c.Purpose != "supplier payment check" || c.AuthnAgeSeconds != "30" || c.AssuranceLevel != "MFA" ||
		c.PrivilegedSessionID != "jit-7" || c.TenantID != "tenant-abc" || c.PrincipalID != "usr-reader" {
		t.Fatalf("decision asked with %+v", c)
	}
	if len(s.sensitiveReads) != 1 {
		t.Fatalf("%d reads recorded", len(s.sensitiveReads))
	}
	e := s.sensitiveReads[0]
	if e.PrincipalID != "usr-reader" || e.Purpose != "supplier payment check" || e.AccessDecisionID != "dec-granted" ||
		e.PrivilegedSessionID != "jit-7" || e.BankAccountID != "acct-1" || e.LegalEntityID != "ent-123" || e.CorrelationID != "corr-9" {
		t.Fatalf("evidence %+v", e)
	}
}

func TestTR14_RefusedReadsRevealNothing(t *testing.T) {
	cases := []struct {
		name      string
		az        handler.AuthZClient
		headers   map[string]string
		storeErr  error
		wantCode  int
		wantError string
		vaultUsed bool
	}{
		{"no purpose", &mockAuthz{allowed: true}, map[string]string{}, nil, http.StatusBadRequest, "purpose_required", false},
		{"blank purpose", &mockAuthz{allowed: true}, map[string]string{"X-Purpose-Context": "   "}, nil, http.StatusBadRequest, "purpose_required", false},
		{"purpose too long", &mockAuthz{allowed: true}, map[string]string{"X-Purpose-Context": strings.Repeat("p", 501)}, nil, http.StatusBadRequest, "purpose_required", false},
		{"step-up needed", &mockAuthz{allowed: true, stepUp: true}, tr14Headers, nil, http.StatusForbidden, "step_up_required", false},
		{"denied", &mockAuthz{allowed: false}, tr14Headers, nil, http.StatusForbidden, "", false},
		{"authorization-svc down", &mockAuthz{err: domain.ErrAuthzServiceUnavailable}, tr14Headers, nil, http.StatusServiceUnavailable, "", false},
		{"client cannot decide a sensitive read", checkOnlyAuthz{}, tr14Headers, nil, http.StatusServiceUnavailable, "", false},
		{"read cannot be recorded", &mockAuthz{allowed: true}, tr14Headers, errors.New("db down"), http.StatusServiceUnavailable, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, v := tr14Store(), &tr14Vault{}
			s.sensitiveReadErr = tc.storeErr
			rr := tr14Read(t, s, tc.az, v, tc.headers)
			if rr.Code != tc.wantCode {
				t.Fatalf("got %d, want %d: %s", rr.Code, tc.wantCode, rr.Body.String())
			}
			if tc.wantError != "" && !strings.Contains(rr.Body.String(), `"`+tc.wantError+`"`) {
				t.Fatalf("want %s: %s", tc.wantError, rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), "NWBK") {
				t.Fatalf("number revealed: %s", rr.Body.String())
			}
			if (v.detokenized > 0) != tc.vaultUsed {
				t.Fatalf("vault called %d times", v.detokenized)
			}
			if len(s.sensitiveReads) != 0 {
				t.Fatalf("a refused read was recorded: %+v", s.sensitiveReads)
			}
		})
	}
}
