package handler_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/purchase-order-svc/internal/contractref"
	"zoiko.io/purchase-order-svc/internal/domain"
	"zoiko.io/purchase-order-svc/internal/handler"
	svcmiddleware "zoiko.io/purchase-order-svc/internal/middleware"
)

// --- stubs ---

type stubContracts struct {
	err   error
	calls int
	got   struct{ tenant, principal, entity, id string }
}

func (c *stubContracts) GetInForce(_ context.Context, tenantID, principalID, legalEntityID, contractID string) (*contractref.Summary, error) {
	c.calls++
	c.got.tenant, c.got.principal, c.got.entity, c.got.id = tenantID, principalID, legalEntityID, contractID
	if c.err != nil {
		return nil, c.err
	}
	return &contractref.Summary{ContractID: contractID, TenantID: tenantID, LegalEntityID: legalEntityID, Status: "EFFECTIVE"}, nil
}

func (s *stubStore) ContractRollups(_ context.Context, tenantID string, ids []string) (map[string]domain.ContractRollup, error) {
	out := map[string]domain.ContractRollup{}
	for _, id := range ids {
		n := 0
		for _, o := range s.orders {
			if o.TenantID == tenantID && o.ContractID != nil && *o.ContractID == id {
				n++
			}
		}
		if n > 0 {
			r := domain.ContractRollup{ContractID: id, Pending: n}
			r.Derive()
			out[id] = r
		}
	}
	return out, nil
}

func matchesContract(o domain.PurchaseOrder, ids []string) bool {
	if len(ids) == 0 {
		return true
	}
	if o.ContractID == nil {
		return false
	}
	for _, id := range ids {
		if id == *o.ContractID {
			return true
		}
	}
	return false
}

// newContractEnv is newEnv with a contract client wired (nil leaves it unwired).
func newContractEnv(cc *stubContracts) *env {
	e := &env{store: newStubStore(), authz: &stubAuthZ{}, pr: &stubPRClient{}, supplier: newStubSupplier(), cases: &stubCases{}}
	e.supplier.active("SUP-1")
	h := handler.New(e.store, e.authz, e.pr, zap.NewNop()).WithSupplierClient(e.supplier).WithProcurementCases(e.cases)
	if cc != nil {
		h.WithContracts(cc)
	}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	handler.RegisterRoutes(r, h)
	e.router = r
	return e
}

func draftUnder(contractID string) domain.CreateDraftRequest {
	r := validDraft()
	r.ContractID = &contractID
	return r
}

// --- tests ---

func TestCreateDraft_RecordsVerifiedContract(t *testing.T) {
	cc := &stubContracts{}
	e := newContractEnv(cc)
	rec := e.post("/v1/purchase-orders/draft", draftUnder("  ctr-123  "), "maker")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	got := decode[domain.OrderDetail](t, rec)
	if got.ContractID == nil || *got.ContractID != "ctr-123" {
		t.Fatalf("contract_id should be recorded trimmed, got %v", got.ContractID)
	}
	if cc.got.id != "ctr-123" || cc.got.tenant != tenantA || cc.got.entity != entityA || cc.got.principal != "maker" {
		t.Fatalf("verification must use the caller's tenant, entity and identity, got %+v", cc.got)
	}
}

func TestCreateDraft_ContractRefused_NothingIsCreated(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"not found":    {domain.ErrContractNotFound, http.StatusUnprocessableEntity, "CONTRACT_NOT_FOUND"},
		"mismatch":     {domain.ErrContractMismatch, http.StatusUnprocessableEntity, "CONTRACT_MISMATCH"},
		"not in force": {domain.ErrContractNotInForce, http.StatusUnprocessableEntity, "CONTRACT_NOT_IN_FORCE"},
		"unavailable":  {domain.ErrContractServiceUnavailable, http.StatusServiceUnavailable, "CONTRACT_SERVICE_UNAVAILABLE"},
	} {
		e := newContractEnv(&stubContracts{err: tc.err})
		rec := e.post("/v1/purchase-orders/draft", draftUnder("ctr-1"), "maker")
		if rec.Code != tc.status || codeOf(t, rec) != tc.code {
			t.Errorf("%s: got %d %s, want %d %s", name, rec.Code, codeOf(t, rec), tc.status, tc.code)
		}
		if len(e.store.orders) != 0 {
			t.Errorf("%s: a refused contract must not create an order", name)
		}
	}
}

func TestCreateDraft_ContractNamedButNoVerifier_FailsClosed(t *testing.T) {
	e := newContractEnv(nil)
	if rec := e.post("/v1/purchase-orders/draft", draftUnder("ctr-1"), "maker"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("an unverifiable contract link must be refused, got %d: %s", rec.Code, rec.Body.String())
	}
	// No contract named: the verifier is irrelevant.
	if rec := e.post("/v1/purchase-orders/draft", validDraft(), "maker"); rec.Code != http.StatusCreated {
		t.Fatalf("an order with no contract must still work, got %d", rec.Code)
	}
}

func TestCreateDraft_BlankContractIsNoContract_AndBadOnesAreRefused(t *testing.T) {
	cc := &stubContracts{}
	e := newContractEnv(cc)
	if rec := e.post("/v1/purchase-orders/draft", draftUnder("   "), "maker"); rec.Code != http.StatusCreated || cc.calls != 0 {
		t.Fatalf("blank contract_id means none: got %d, verifier calls %d", rec.Code, cc.calls)
	}
	for _, bad := range []string{"has space", "a,b", string(make([]byte, 200))} {
		if rec := e.post("/v1/purchase-orders/draft", draftUnder(bad), "maker"); rec.Code != http.StatusBadRequest {
			t.Errorf("contract_id %q: expected 400, got %d", bad, rec.Code)
		}
	}
}

func TestListOrders_FiltersByContractIDs_AndRollup(t *testing.T) {
	e := newContractEnv(&stubContracts{})
	for _, c := range []string{"ctr-a", "ctr-a", "ctr-b"} {
		if rec := e.post("/v1/purchase-orders/draft", draftUnder(c), "maker"); rec.Code != http.StatusCreated {
			t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
		}
	}
	e.post("/v1/purchase-orders/draft", validDraft(), "maker") // no contract

	got := decode[[]domain.PurchaseOrder](t, e.do(http.MethodGet, "/v1/purchase-orders/?contract_ids=ctr-a", nil, "reader"))
	if len(got) != 2 {
		t.Fatalf("expected the 2 orders under ctr-a, got %d", len(got))
	}
	if all := decode[[]domain.PurchaseOrder](t, e.do(http.MethodGet, "/v1/purchase-orders/", nil, "reader")); len(all) != 4 {
		t.Fatalf("no filter must return every order, got %d", len(all))
	}

	rec := e.do(http.MethodGet, "/v1/purchase-orders/contract-rollup?contract_ids=ctr-a,ctr-none", nil, "reader")
	if rec.Code != http.StatusOK {
		t.Fatalf("rollup: %d %s", rec.Code, rec.Body.String())
	}
	body := decode[struct {
		Contracts map[string]domain.ContractRollup `json:"contracts"`
	}](t, rec)
	if body.Contracts["ctr-a"].Pending != 2 {
		t.Errorf("ctr-a pending = %d, want 2", body.Contracts["ctr-a"].Pending)
	}
	none, ok := body.Contracts["ctr-none"]
	if !ok || none.ReceiptStatus != domain.ContractFulfilNoOrders || none.InvoiceStatus != domain.ContractFulfilNoOrders {
		t.Errorf("a contract with no order must be reported NO_ORDERS, not omitted: %+v ok=%v", none, ok)
	}
}

func TestContractRollup_Validation(t *testing.T) {
	e := newContractEnv(&stubContracts{})
	if rec := e.do(http.MethodGet, "/v1/purchase-orders/contract-rollup", nil, "reader"); rec.Code != http.StatusBadRequest {
		t.Errorf("missing ids: expected 400, got %d", rec.Code)
	}
	if rec := e.do(http.MethodGet, "/v1/purchase-orders/contract-rollup?contract_ids=has%20space", nil, "reader"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad id: expected 400, got %d", rec.Code)
	}
	if rec := e.doAs(http.MethodGet, "/v1/purchase-orders/contract-rollup?contract_ids=ctr-a", nil, "reader", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no tenant scope: expected 401, got %d", rec.Code)
	}
}
