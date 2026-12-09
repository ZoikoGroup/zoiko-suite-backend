package handler

import (
	"context"
	"net/http"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// commercialStatuses is what the commercial register lists when the caller does
// not narrow it: contracts that have been executed or are in force. A draft or
// a contract under review is not yet a commitment to deliver or renew.
var commercialStatuses = []domain.ContractStatus{domain.ContractStatusExecuted, domain.ContractStatusEffective}

// ListCommercial serves GET /v1/contracts/commercial: the commercial register.
// Each row is one contract (the commitment) with its renewal position, computed
// from the contract's own dates. It accepts the same filters and paging as
// GET /v1/contracts; "total" is the number of matches, not the page size.
//
// Axes owned by other services (delivery from obligation-tracking-svc, supplier
// order state from purchase-order-svc) are added to a row only when they have
// actually been read; an axis that is absent has not been read, and is not
// reported as zero.
func (h *Handler) ListCommercial(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	f, ok := parseContractFilter(w, r)
	if !ok {
		return
	}
	if len(f.Statuses) == 0 {
		f.Statuses = commercialStatuses
	}
	contracts, total, err := h.store.ListContracts(r.Context(), f)
	if err != nil {
		h.writeLifecycleErr(w, "failed to list commercial register", err)
		return
	}
	now := time.Now()
	deliveries := h.deliveryFor(r.Context(), principalID, contracts)
	rows := make([]domain.CommercialRow, 0, len(contracts))
	for _, c := range contracts {
		rows = append(rows, domain.CommercialRow{Contract: c, Renewal: domain.ComputeRenewal(c, now), Delivery: deliveries[c.ContractID]})
	}
	limit := f.Limit
	if limit <= 0 {
		limit = domain.DefaultListLimit
	}
	if limit > domain.MaxListLimit {
		limit = domain.MaxListLimit
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"items": rows, "total": total, "limit": limit, "offset": f.Offset, "as_of": now.UTC(),
	})
}

// deliveryFor reads the delivery position of each contract on the page with one
// call. If the obligation service cannot be read, every row says so; none is
// shown as on track, and none as having no commitments.
func (h *Handler) deliveryFor(ctx context.Context, principalID string, contracts []domain.Contract) map[string]domain.DeliveryPosition {
	out := make(map[string]domain.DeliveryPosition, len(contracts))
	ids := make([]string, 0, len(contracts))
	for _, c := range contracts {
		ids = append(ids, c.ContractID)
	}
	unavailable := func(detail string) map[string]domain.DeliveryPosition {
		for _, id := range ids {
			out[id] = domain.DeliveryUnavailablePosition(detail)
		}
		return out
	}
	if len(ids) == 0 {
		return out
	}
	if h.obligations == nil {
		return unavailable("the obligation service is not configured")
	}
	rollups, err := h.obligations.Rollup(ctx, middleware.GetTenantID(ctx), principalID, ids)
	if err != nil {
		return unavailable("the obligation service could not be read")
	}
	for _, id := range ids {
		if r, ok := rollups[id]; ok {
			out[id] = domain.ComputeDelivery(&r)
		} else {
			out[id] = domain.ComputeDelivery(nil)
		}
	}
	return out
}
