package handler

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

type stubPurchaseOrders struct {
	positions map[string]domain.SupplierPosition
	err       error
	asked     []string
	principal string
}

func (s *stubPurchaseOrders) Rollup(_ context.Context, _, principal string, ids []string) (map[string]domain.SupplierPosition, error) {
	s.asked, s.principal = ids, principal
	return s.positions, s.err
}

func supplierFixture(po PurchaseOrderReader) *Handler {
	st := newStubStore()
	for _, id := range []string{"ctr-1", "ctr-2"} {
		st.contracts[id] = &domain.Contract{ContractID: id, TenantID: "tenant-test-01", LegalEntityID: "le-001", Status: domain.ContractStatusEffective}
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop())
	if po != nil {
		h.WithPurchaseOrders(po)
	}
	return h
}

func supplierOf(rows []domain.CommercialRow, id string) domain.SupplierPosition {
	for _, r := range rows {
		if r.Contract.ContractID == id {
			return r.Supplier
		}
	}
	return domain.SupplierPosition{Detail: "row not found"}
}

func TestCommercial_SupplierAxisIsReadAndAttached(t *testing.T) {
	po := &stubPurchaseOrders{positions: map[string]domain.SupplierPosition{
		"ctr-1": {Available: true, IssuedOrders: 2, ReceiptStatus: "PARTIAL", InvoiceStatus: "NOT_STARTED"},
		"ctr-2": {Available: true, ReceiptStatus: "NO_ORDERS", InvoiceStatus: "NO_ORDERS"},
	}}
	rows := commercialRows(t, supplierFixture(po))
	if got := supplierOf(rows, "ctr-1"); !got.Available || got.ReceiptStatus != "PARTIAL" || got.IssuedOrders != 2 {
		t.Errorf("ctr-1: %+v", got)
	}
	if got := supplierOf(rows, "ctr-2"); !got.Available || got.ReceiptStatus != "NO_ORDERS" {
		t.Errorf("ctr-2: %+v", got)
	}
	if len(po.asked) != 2 || po.principal != "user-test-01" {
		t.Errorf("one call for the page with the caller's identity, got ids=%v principal=%q", po.asked, po.principal)
	}
}

func TestCommercial_SupplierAxisUnavailableIsNeverNoOrders(t *testing.T) {
	for name, po := range map[string]PurchaseOrderReader{
		"not configured":  nil,
		"errors":          &stubPurchaseOrders{err: errors.New("down")},
		"gives no answer": &stubPurchaseOrders{positions: map[string]domain.SupplierPosition{}},
	} {
		rows := commercialRows(t, supplierFixture(po))
		for _, id := range []string{"ctr-1", "ctr-2"} {
			got := supplierOf(rows, id)
			if got.Available || got.ReceiptStatus != "" || got.Detail == "" {
				t.Errorf("%s/%s: must be unavailable with a reason and no status, got %+v", name, id, got)
			}
		}
	}
}
