package handler

import (
	"context"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// PurchaseOrderReader reads the supplier-side position of a set of contracts
// from purchase-order-svc. Every id asked about is present in a successful
// answer.
type PurchaseOrderReader interface {
	Rollup(ctx context.Context, tenantID, principalID string, contractIDs []string) (map[string]domain.SupplierPosition, error)
}

// WithPurchaseOrders wires the supplier axis of the commercial register.
func (h *Handler) WithPurchaseOrders(p PurchaseOrderReader) *Handler {
	h.purchaseOrders = p
	return h
}

// supplierFor reads the supplier position of each contract on the page with one
// call. If purchase-order-svc cannot be read, every row says so; none is shown
// as having no orders.
func (h *Handler) supplierFor(ctx context.Context, principalID string, contracts []domain.Contract) map[string]domain.SupplierPosition {
	out := make(map[string]domain.SupplierPosition, len(contracts))
	ids := make([]string, 0, len(contracts))
	for _, c := range contracts {
		ids = append(ids, c.ContractID)
	}
	if len(ids) == 0 {
		return out
	}
	unavailable := func(detail string) map[string]domain.SupplierPosition {
		for _, id := range ids {
			out[id] = domain.SupplierUnavailable(detail)
		}
		return out
	}
	if h.purchaseOrders == nil {
		return unavailable("the purchase order service is not configured")
	}
	got, err := h.purchaseOrders.Rollup(ctx, middleware.GetTenantID(ctx), principalID, ids)
	if err != nil {
		return unavailable("the purchase order service could not be read")
	}
	for _, id := range ids {
		if p, ok := got[id]; ok {
			out[id] = p
		} else {
			out[id] = domain.SupplierUnavailable("the purchase order service gave no answer for this contract")
		}
	}
	return out
}
