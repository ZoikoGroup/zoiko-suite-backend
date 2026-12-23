package handler_test

// XC-16: payment-initiation-adapter-svc (BNK-06) verifies a treasury payment
// by calling back GET /v1/treasury/transfers/{id}/fingerprint while the
// payment is being submitted, and accepts it only from the status treasury
// sends it from. Treasury's other tests replace BNK-06 with a stub that
// accepts anything, which is how every cross-entity payment came to be
// refused in a real deployment with nothing failing here. bnk06Callback
// makes that round trip in process, applying BNK-06's rule
// (payment-initiation-adapter-svc internal/clients/treasury.go).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

type bnk06Callback struct {
	mockTransferClients
	router   http.Handler
	answer   map[string]any
	accepted bool
}

var errBNK06Refused = errors.New("BNK-06: authorization_fingerprint does not match the live treasury transfer record")

func (c *bnk06Callback) SubmitTreasuryPayment(ctx context.Context, tenantID, principalID, correlationID, legalEntityID, paymentKey, payerAccountRef, payeeRef, fingerprint string, amount domain.Decimal, currency string, executionDate time.Time) (string, error) {
	// BNK-06 sends only the tenant on this call.
	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/transfers/"+paymentKey+"/fingerprint", nil)
	req.Header.Set("X-Tenant-Id", tenantID)
	rr := httptest.NewRecorder()
	c.router.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), tenantID)))
	if rr.Code != http.StatusOK {
		return "", errors.New("BNK-06: treasury fingerprint lookup unavailable")
	}
	c.answer = map[string]any{}
	if err := json.Unmarshal(rr.Body.Bytes(), &c.answer); err != nil {
		return "", err
	}
	cross, ok := c.answer["is_cross_entity"].(bool)
	if !ok {
		return "", errors.New("BNK-06: treasury did not say whether the transfer is cross-entity")
	}
	want := "APPROVED"
	if cross {
		want = "AUTHORIZED"
	}
	if c.answer["status"] != want || c.answer["fingerprint"] != fingerprint {
		return "", errBNK06Refused
	}
	c.accepted = true
	return "attempt-1", nil
}

func xc16Router(s *mockStore) (chi.Router, *bnk06Callback) {
	cb := &bnk06Callback{}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, cb, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	cb.router = r
	return r, cb
}

func xc16Seed(s *mockStore, crossEntity bool) {
	target := "ent-123"
	if crossEntity {
		target = "ent-456"
	}
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: target, CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved, IsCrossEntity: crossEntity,
		Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
}

// A cross-entity transfer, once authorized, is accepted by BNK-06's check.
func TestXC16_CrossEntityPaymentPassesBNK06Verification(t *testing.T) {
	s := newMockStore()
	xc16Seed(s, true)
	r, cb := xc16Router(s)
	if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/authorize", nil, "authorizer-1"); rr.Code != http.StatusOK {
		t.Fatalf("authorize: %d %s", rr.Code, rr.Body.String())
	}
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK || !cb.accepted {
		t.Fatalf("execute: %d %s; BNK-06 accepted=%v, treasury answered %v", rr.Code, rr.Body.String(), cb.accepted, cb.answer)
	}
	if cb.answer["is_cross_entity"] != true || cb.answer["status"] != domain.TransferAuthorized {
		t.Fatalf("fingerprint answer %v, want is_cross_entity true and status AUTHORIZED", cb.answer)
	}
}

// A same-entity transfer still passes from APPROVED.
func TestXC16_SameEntityPaymentPassesBNK06Verification(t *testing.T) {
	s := newMockStore()
	xc16Seed(s, false)
	r, cb := xc16Router(s)
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK || !cb.accepted {
		t.Fatalf("execute: %d %s; BNK-06 accepted=%v, treasury answered %v", rr.Code, rr.Body.String(), cb.accepted, cb.answer)
	}
	if cb.answer["is_cross_entity"] != false || cb.answer["status"] != domain.TransferApproved {
		t.Fatalf("fingerprint answer %v, want is_cross_entity false and status APPROVED", cb.answer)
	}
}

// The flag is the transfer's own classification, read in the same request
// as the fingerprint, and is always present (false is sent, not omitted).
func TestXC16_FingerprintAnswerAlwaysCarriesTheFlag(t *testing.T) {
	for _, cross := range []bool{true, false} {
		s := newMockStore()
		xc16Seed(s, cross)
		r, _ := xc16Router(s)
		req := httptest.NewRequest(http.MethodGet, "/v1/treasury/transfers/t1/fingerprint", nil)
		req.Header.Set("X-Tenant-Id", "tenant-abc")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
		var body map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		if v, present := body["is_cross_entity"]; !present || v != cross {
			t.Fatalf("cross-entity %v: is_cross_entity = %v (present %v); body %s", cross, v, present, rr.Body.String())
		}
	}
}
