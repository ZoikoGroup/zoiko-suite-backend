package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	authzpkg "zoiko.io/payable-open-item-svc/internal/authz"
	"zoiko.io/payable-open-item-svc/internal/domain"
	"zoiko.io/payable-open-item-svc/internal/events"
	"zoiko.io/payable-open-item-svc/internal/handler"
	"zoiko.io/payable-open-item-svc/internal/middleware"
	"zoiko.io/payable-open-item-svc/internal/paymentstatus"
)

// ── stub publisher ───────────────────────────────────────────────────────────

type stubPublisher struct{ calls int }

func (p *stubPublisher) Publish(_ context.Context, _ events.PublishParams) error {
	p.calls++
	return nil
}

var _ events.Publisher = (*stubPublisher)(nil)

// ── stub authz ───────────────────────────────────────────────────────────────

type stubAuthz struct{ deny bool }

func (a *stubAuthz) CheckAllowed(_ context.Context, _, _, _ string) error {
	if a.deny {
		return authzpkg.ErrAuthorizationDenied
	}
	return nil
}

// ── stub BNK-07 ─────────────────────────────────────────────────────────────

// stubBank reports every payment SETTLED for testLegalEntity unless a test
// overrides it.
type stubBank struct {
	states map[string]paymentstatus.PaymentState
	fail   bool
}

func (b *stubBank) GetStatus(_ context.Context, _, _, paymentID string) (*paymentstatus.PaymentState, error) {
	if b.fail {
		return nil, paymentstatus.ErrUnavailable
	}
	if s, ok := b.states[paymentID]; ok {
		return &s, nil
	}
	return &paymentstatus.PaymentState{PaymentID: paymentID, LegalEntityID: testLegalEntity, Status: "SETTLED"}, nil
}

// ── test harness ─────────────────────────────────────────────────────────────

const testTenant = "tenant-ap08-1"
const testLegalEntity = "le-ap08-1"

func newTestRouter(st *stubStore, pub *stubPublisher, az *stubAuthz) chi.Router {
	return newTestRouterWithBank(st, pub, az, &stubBank{states: map[string]paymentstatus.PaymentState{}})
}

func newTestRouterWithBank(st *stubStore, pub *stubPublisher, az *stubAuthz, bank *stubBank) chi.Router {
	logger := zap.NewNop()
	h := handler.New(st, pub, az, bank, logger)
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, h)
	return r
}

func doRequestAs(r http.Handler, method, path string, body interface{}, tenantID, principalID string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", principalID)
	if tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doRequest(r http.Handler, method, path string, body interface{}, tenantID string) *httptest.ResponseRecorder {
	return doRequestAs(r, method, path, body, tenantID, "principal-operator")
}

func createPayable(t *testing.T, r http.Handler, sourceRef string, amount float64) *domain.PayableOpenItem {
	t.Helper()
	req := domain.CreatePayableRequest{
		LegalEntityID: testLegalEntity, SourceType: domain.SourceExpenseClaim, SourceReference: sourceRef,
		PayeeRef: "payee-" + sourceRef, OriginalAmount: amount, Currency: "USD",
		DueDate: time.Now().UTC().Add(24 * time.Hour),
	}
	w := doRequest(r, http.MethodPost, "/ap08/payables/", req, testTenant)
	if w.Code != http.StatusCreated {
		t.Fatalf("createPayable: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var p domain.PayableOpenItem
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return &p
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestCreatePayableFromApprovedSource(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-1", 500)
	if p.Status != domain.StatusOpen || p.ResidualAmount != 500 {
		t.Fatalf("expected OPEN with residual 500, got %s / %.2f", p.Status, p.ResidualAmount)
	}
}

// TestCreatePayableFromApprovedSource_DuplicateSource_Idempotent is
// negative-path #4 ("AP totals match GL but duplicate/missing open items
// remain") — a repeat call for the same source returns the existing row.
func TestCreatePayableFromApprovedSource_DuplicateSource_Idempotent(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	first := createPayable(t, r, "claim-2", 300)

	// A true retry resends the same request, due date included (tracker ID-06: a different due date is a conflict).
	req := domain.CreatePayableRequest{
		LegalEntityID: testLegalEntity, SourceType: domain.SourceExpenseClaim, SourceReference: "claim-2",
		PayeeRef: "payee-claim-2", OriginalAmount: 300, Currency: "USD", DueDate: first.DueDate,
	}
	w := doRequest(r, http.MethodPost, "/ap08/payables/", req, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 idempotent replay, got %d: %s", w.Code, w.Body.String())
	}
	var second domain.PayableOpenItem
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	if second.PayableID != first.PayableID {
		t.Fatalf("expected the same payable returned, got a different one")
	}
}

func TestApplyConfirmedPayment_PartialThenFull(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-3", 100)

	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
		domain.ApplyConfirmedPaymentRequest{Amount: 60, ProviderPaymentRef: "pay-evt-1", Bnk07PaymentID: "pay-evt-1"}, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp1 struct {
		Payable domain.PayableOpenItem `json:"payable"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp1)
	if resp1.Payable.Status != domain.StatusPartiallySettled || resp1.Payable.ResidualAmount != 40 {
		t.Fatalf("expected PARTIALLY_SETTLED residual 40, got %s / %.2f", resp1.Payable.Status, resp1.Payable.ResidualAmount)
	}

	w = doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
		domain.ApplyConfirmedPaymentRequest{Amount: 40, ProviderPaymentRef: "pay-evt-2", Bnk07PaymentID: "pay-evt-2"}, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp2 struct {
		Payable domain.PayableOpenItem `json:"payable"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp2)
	if resp2.Payable.Status != domain.StatusSettled || resp2.Payable.ResidualAmount != 0 {
		t.Fatalf("expected SETTLED residual 0, got %s / %.2f", resp2.Payable.Status, resp2.Payable.ResidualAmount)
	}
}

// TestApplyConfirmedPayment_ReplayedRef_Idempotent is negative-path #3
// ("confirmed payment applied twice").
func TestApplyConfirmedPayment_ReplayedRef_Idempotent(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-4", 100)

	req := domain.ApplyConfirmedPaymentRequest{Amount: 100, ProviderPaymentRef: "pay-evt-dup", Bnk07PaymentID: "pay-evt-dup"}
	doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment", req, testTenant)

	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment", req, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Applied bool `json:"applied"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Applied {
		t.Fatalf("expected applied=false for a replayed payment reference")
	}
}

// TestApplyConfirmedPayment_ExceedsResidual_Blocked verifies the residual
// cannot go negative through a payment (only a supplier credit may).
func TestApplyConfirmedPayment_ExceedsResidual_Blocked(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-5", 100)

	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
		domain.ApplyConfirmedPaymentRequest{Amount: 150, ProviderPaymentRef: "pay-evt-over", Bnk07PaymentID: "pay-evt-over"}, testTenant)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 residual would go negative, got %d: %s", w.Code, w.Body.String())
	}
}

// TestApplyConfirmedPayment_NotSettledAtBank_Refused is negative-path #35:
// no payable is settled unless BNK-07 itself reports the payment SETTLED
// for this legal entity with no open conflict.
func TestApplyConfirmedPayment_NotSettledAtBank_Refused(t *testing.T) {
	cases := map[string]paymentstatus.PaymentState{
		"only submitted":     {LegalEntityID: testLegalEntity, Status: "SUBMITTED"},
		"other legal entity": {LegalEntityID: "le-other", Status: "SETTLED"},
		"open conflict":      {LegalEntityID: testLegalEntity, Status: "SETTLED", HasOpenConflict: true},
		"unknown to banking": {},
	}
	for name, state := range cases {
		t.Run(name, func(t *testing.T) {
			st := newStubStore()
			bank := &stubBank{states: map[string]paymentstatus.PaymentState{"pay-x": state}}
			r := newTestRouterWithBank(st, &stubPublisher{}, &stubAuthz{}, bank)
			p := createPayable(t, r, "claim-bank-"+name, 100)

			w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
				domain.ApplyConfirmedPaymentRequest{Amount: 100, ProviderPaymentRef: "pay-x", Bnk07PaymentID: "pay-x"}, testTenant)
			if w.Code != http.StatusConflict {
				t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
			}
			if st.payables[p.PayableID].ResidualAmount != 100 {
				t.Fatalf("expected nothing applied, residual %.2f", st.payables[p.PayableID].ResidualAmount)
			}
		})
	}
}

func TestApplyConfirmedPayment_BankingUnavailable_FailsClosed(t *testing.T) {
	r := newTestRouterWithBank(newStubStore(), &stubPublisher{}, &stubAuthz{}, &stubBank{fail: true})
	p := createPayable(t, r, "claim-bank-down", 100)
	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
		domain.ApplyConfirmedPaymentRequest{Amount: 100, ProviderPaymentRef: "pay-y", Bnk07PaymentID: "pay-y"}, testTenant)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", w.Code, w.Body.String())
	}
}

func TestApplyConfirmedPayment_MissingBankingReference_Rejected(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-no-ref", 100)
	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
		domain.ApplyConfirmedPaymentRequest{Amount: 100, ProviderPaymentRef: "pay-z"}, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without bnk07_payment_id, got %d: %s", w.Code, w.Body.String())
	}
}

// TestApplyConfirmedPayment_NetPlusWithholding_FullySettles: paying 90 net
// with 10 withheld extinguishes a 100 liability.
func TestApplyConfirmedPayment_NetPlusWithholding_FullySettles(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "inv-wht", 100)

	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
		domain.ApplyConfirmedPaymentRequest{Amount: 90, WithholdingAmount: 10, ProviderPaymentRef: "pay-wht", Bnk07PaymentID: "pay-wht"}, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Payable domain.PayableOpenItem `json:"payable"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Payable.Status != domain.StatusSettled || resp.Payable.ResidualAmount != 0 {
		t.Fatalf("expected SETTLED residual 0, got %s / %.2f", resp.Payable.Status, resp.Payable.ResidualAmount)
	}
}

func TestApplySupplierCredit_CanTakeResidualNegative(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-6", 100)

	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-supplier-credit",
		domain.ApplySupplierCreditRequest{Amount: 150, CreditRef: "credit-1", Reason: "overpayment credit"}, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var updated domain.PayableOpenItem
	_ = json.Unmarshal(w.Body.Bytes(), &updated)
	if updated.ResidualAmount != -50 || updated.Status != domain.StatusSettled {
		t.Fatalf("expected residual -50 and SETTLED, got %.2f / %s", updated.ResidualAmount, updated.Status)
	}
}

// TestGetPaymentEligibility_ExcludesDisputedAndHeld is negative-path #2
// ("disputed payable included as eligible payment").
func TestGetPaymentEligibility_ExcludesDisputedAndHeld(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	eligible := createPayable(t, r, "claim-7", 100)
	disputed := createPayable(t, r, "claim-8", 100)
	held := createPayable(t, r, "claim-9", 100)

	doRequest(r, http.MethodPost, "/ap08/payables/"+disputed.PayableID+"/dispute", domain.OpenDisputeRequest{Reason: "quality issue"}, testTenant)
	doRequest(r, http.MethodPost, "/ap08/payables/"+held.PayableID+"/hold", domain.PlaceHoldRequest{Reason: "under review"}, testTenant)

	w := doRequest(r, http.MethodGet, "/ap08/payment-eligibility?legal_entity_id="+testLegalEntity, nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data []domain.PayableOpenItem `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	found := map[string]bool{}
	for _, p := range resp.Data {
		found[p.PayableID] = true
	}
	if !found[eligible.PayableID] {
		t.Fatalf("expected the undisputed, unheld payable to be eligible")
	}
	if found[disputed.PayableID] {
		t.Fatalf("expected the disputed payable to be excluded from eligibility")
	}
	if found[held.PayableID] {
		t.Fatalf("expected the held payable to be excluded from eligibility")
	}
}

func TestClosePayable_RequiresFullySettledAndNotHeldOrDisputed(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-10", 100)

	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/close", nil, testTenant)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 not fully settled, got %d: %s", w.Code, w.Body.String())
	}

	doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
		domain.ApplyConfirmedPaymentRequest{Amount: 100, ProviderPaymentRef: "pay-close-1", Bnk07PaymentID: "pay-close-1"}, testTenant)

	w = doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/close", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 closing settled payable, got %d: %s", w.Code, w.Body.String())
	}
}

func TestClosePayable_HeldBlocksClose(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-11", 100)
	doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/apply-confirmed-payment",
		domain.ApplyConfirmedPaymentRequest{Amount: 100, ProviderPaymentRef: "pay-close-2", Bnk07PaymentID: "pay-close-2"}, testTenant)
	doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/hold", domain.PlaceHoldRequest{Reason: "audit hold"}, testTenant)

	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/close", nil, testTenant)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 held blocks close, got %d: %s", w.Code, w.Body.String())
	}
}

func TestGetSupplierBalance(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	req1 := domain.CreatePayableRequest{
		LegalEntityID: testLegalEntity, SourceType: domain.SourceExpenseClaim, SourceReference: "claim-12",
		PayeeRef: "payee-shared", OriginalAmount: 100, Currency: "USD", DueDate: time.Now().UTC().Add(24 * time.Hour),
	}
	req2 := domain.CreatePayableRequest{
		LegalEntityID: testLegalEntity, SourceType: domain.SourceExpenseClaim, SourceReference: "claim-13",
		PayeeRef: "payee-shared", OriginalAmount: 50, Currency: "USD", DueDate: time.Now().UTC().Add(24 * time.Hour),
	}
	doRequest(r, http.MethodPost, "/ap08/payables/", req1, testTenant)
	doRequest(r, http.MethodPost, "/ap08/payables/", req2, testTenant)

	w := doRequest(r, http.MethodGet, "/ap08/supplier-balance?payee_ref=payee-shared", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		OpenBalance float64 `json:"open_balance"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.OpenBalance != 150 {
		t.Fatalf("expected combined open balance 150, got %.2f", resp.OpenBalance)
	}
}

func TestGetPayableBySource(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-15", 100)

	w := doRequest(r, http.MethodGet, "/ap08/payables/by-source?source_type=EXPENSE_CLAIM&source_reference=claim-15", nil, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var found domain.PayableOpenItem
	_ = json.Unmarshal(w.Body.Bytes(), &found)
	if found.PayableID != p.PayableID {
		t.Fatalf("expected the same payable found by source, got a different one")
	}
}

func TestGetPayableBySource_NotFound(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	w := doRequest(r, http.MethodGet, "/ap08/payables/by-source?source_type=EXPENSE_CLAIM&source_reference=does-not-exist", nil, testTenant)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

func TestGetPayable_NotFound(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	w := doRequest(r, http.MethodGet, "/ap08/payables/does-not-exist", nil, testTenant)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

func TestResolvePayableDispute(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	p := createPayable(t, r, "claim-14", 100)
	doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/dispute", domain.OpenDisputeRequest{Reason: "quantity mismatch"}, testTenant)

	w := doRequest(r, http.MethodPost, "/ap08/payables/"+p.PayableID+"/resolve-dispute", domain.ResolveDisputeRequest{Resolution: "confirmed correct"}, testTenant)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var updated domain.PayableOpenItem
	_ = json.Unmarshal(w.Body.Bytes(), &updated)
	if updated.IsDisputed {
		t.Fatalf("expected dispute resolved, still disputed")
	}
}
