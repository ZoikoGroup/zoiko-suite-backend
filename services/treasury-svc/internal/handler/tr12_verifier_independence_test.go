package handler_test

// Tracker TR-12 (treasury A7): BNK-01 "Creator cannot approve own high-risk
// ownership change where maker-checker applies". An account with no recorded
// creator cannot be verified (409); the creator cannot, whatever whitespace
// either side carries (403); the store's own refusals keep their meaning.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

func TestTR12_VerifyOwnership_VerifierIndependence(t *testing.T) {
	cases := []struct {
		name, creator string
		storeErr      error
		wantCode      int
		wantError     string
		wantStoreCall bool
	}{
		{name: "no recorded creator", creator: "", wantCode: http.StatusConflict, wantError: "account_creator_unknown"},
		{name: "blank creator", creator: "   ", wantCode: http.StatusConflict, wantError: "account_creator_unknown"},
		{name: "creator with whitespace", creator: " usr-verifier ", wantCode: http.StatusForbidden, wantError: "self_verification_forbidden"},
		{name: "independent verifier", creator: "usr-creator", wantCode: http.StatusOK, wantStoreCall: true},
		// The store repeats both checks on the locked row.
		{name: "store: creator unknown", creator: "usr-creator", storeErr: domain.ErrAccountCreatorUnknown,
			wantCode: http.StatusConflict, wantError: "account_creator_unknown", wantStoreCall: true},
		{name: "store: self verification", creator: "usr-creator", storeErr: domain.ErrSelfVerificationForbidden,
			wantCode: http.StatusForbidden, wantError: "self_verification_forbidden", wantStoreCall: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newMockStore()
			acctID := "acct-1"
			s.bankAccounts[acctID] = &domain.BankAccount{
				BankAccountID: acctID, LegalEntityID: "ent-123", CurrencyCode: "USD",
				AccountStatus: domain.BankAccountPendingVerification, CreatedByPrincipalID: tc.creator,
			}
			s.bnk01Err = tc.storeErr
			h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
			r := chi.NewRouter()
			handler.RegisterRoutes(r, h)

			body := []byte(`{"verification_method":"MICRO_DEPOSIT","evidence_ref":"ref-1"}`)
			req := httptest.NewRequest(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/verify-ownership", bytes.NewReader(body))
			req.Header.Set("X-Tenant-Id", "tenant-abc")
			req.Header.Set("X-Principal-Id", "usr-verifier")
			req.Header.Set("If-Match", `"v1"`)
			rr := httptest.NewRecorder()
			r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

			if rr.Code != tc.wantCode {
				t.Fatalf("got %d, want %d: %s", rr.Code, tc.wantCode, rr.Body.String())
			}
			if tc.wantError != "" {
				if !bytes.Contains(rr.Body.Bytes(), []byte(`"`+tc.wantError+`"`)) {
					t.Fatalf("want error %s, got %s", tc.wantError, rr.Body.String())
				}
			}
			if called := len(s.evidence[acctID]) > 0; called != (tc.wantStoreCall && tc.storeErr == nil) {
				t.Fatalf("evidence recorded = %v", called)
			}
		})
	}
}
