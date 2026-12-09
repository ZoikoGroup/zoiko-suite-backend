package handler_test

import (
	"net/http"
	"testing"

	"zoiko.io/purchase-order-svc/internal/domain"
)

const (
	reqA = "11111111-1111-4111-8111-111111111111"
	reqB = "22222222-2222-4222-8222-222222222222"
	reqC = "33333333-3333-4333-8333-333333333333"
)

func seedLinkedOrder(e *env, poID string, requestID *string) {
	e.store.orders[poID] = &domain.OrderDetail{PurchaseOrder: domain.PurchaseOrder{
		PurchaseOrderID: poID, TenantID: tenantA, PurchaseRequestID: requestID, Status: domain.OrderStatusDraft,
	}}
}

func TestListOrders_FiltersByPurchaseRequestIDs(t *testing.T) {
	e := newEnv()
	a, b := reqA, reqB
	seedLinkedOrder(e, "po-a", &a)
	seedLinkedOrder(e, "po-b", &b)
	seedLinkedOrder(e, "po-none", nil)

	rec := e.do(http.MethodGet, "/v1/purchase-orders/?purchase_request_ids="+reqA+","+reqC, nil, "reader")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got := decode[[]domain.PurchaseOrder](t, rec)
	if len(got) != 1 || got[0].PurchaseOrderID != "po-a" {
		t.Fatalf("expected only the order raised from requisition A, got %+v", got)
	}

	if all := decode[[]domain.PurchaseOrder](t, e.do(http.MethodGet, "/v1/purchase-orders/", nil, "reader")); len(all) != 3 {
		t.Fatalf("no filter must return every order, got %d", len(all))
	}
}

func TestListOrders_MalformedPurchaseRequestIDs_Refused(t *testing.T) {
	e := newEnv()
	if rec := e.do(http.MethodGet, "/v1/purchase-orders/?purchase_request_ids=nope", nil, "reader"); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a non-UUID id, got %d: %s", rec.Code, rec.Body.String())
	}
}
