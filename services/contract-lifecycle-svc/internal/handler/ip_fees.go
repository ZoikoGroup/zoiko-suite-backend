package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// IPFeeHandler serves LEG-11 fee tracking. It reuses the IP handler's guard, authorisation and error mapping, and
// adds only the fee store. Fees are read with IP_ASSET_READ and changed with IP_ASSET_UPDATE.
type IPFeeHandler struct {
	*IPHandler
	fees store.IPFeeStore
}

func NewIPFeeHandler(base *IPHandler, fees store.IPFeeStore) *IPFeeHandler {
	return &IPFeeHandler{IPHandler: base, fees: fees}
}

func RegisterIPFeeRoutes(r chi.Router, f *IPFeeHandler) {
	r.Get("/v1/ip-fees", f.RegisterFees)
	r.Post("/v1/ip-assets/{id}/fees", f.Add)
	r.Get("/v1/ip-assets/{id}/fees", f.List)
	r.Post("/v1/ip-assets/{id}/fees/{fee_id}/pay", f.Pay)
	r.Post("/v1/ip-assets/{id}/fees/{fee_id}/waive", f.Waive)
}

func (f *IPFeeHandler) feeErr(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, domain.ErrIPFeeNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrIPFeeSettled):
		writeError(w, http.StatusConflict, err.Error())
	default:
		f.writeIPErr(w, what, err)
	}
}

func (f *IPFeeHandler) Add(w http.ResponseWriter, r *http.Request) {
	var req domain.AddIPFeeRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := f.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	fee, err := f.fees.AddIPFee(r.Context(), a.AssetID, req, f.today(), auditOf(r, who))
	if err != nil {
		f.feeErr(w, "failed to add fee", err)
		return
	}
	writeJSON(w, http.StatusCreated, fee)
}

func (f *IPFeeHandler) List(w http.ResponseWriter, r *http.Request) {
	a, _, ok := f.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := f.fees.ListIPFees(r.Context(), a.AssetID, f.today())
	if err != nil {
		f.feeErr(w, "failed to list fees", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"fees": list, "count": len(list), "outstanding_by_currency": domain.OutstandingByCurrency(list)})
}

func (f *IPFeeHandler) Pay(w http.ResponseWriter, r *http.Request) {
	var req domain.PayIPFeeRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(f.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := f.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	fee, err := f.fees.PayIPFee(r.Context(), a.AssetID, chi.URLParam(r, "fee_id"), req, f.today(), auditOf(r, who))
	if err != nil {
		f.feeErr(w, "failed to record payment", err)
		return
	}
	writeJSON(w, http.StatusOK, fee)
}

func (f *IPFeeHandler) Waive(w http.ResponseWriter, r *http.Request) {
	var req domain.WaiveIPFeeRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := f.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	fee, err := f.fees.WaiveIPFee(r.Context(), a.AssetID, chi.URLParam(r, "fee_id"), req, f.today(), auditOf(r, who))
	if err != nil {
		f.feeErr(w, "failed to waive fee", err)
		return
	}
	writeJSON(w, http.StatusOK, fee)
}

// RegisterFees lists the entity's fees across its live assets. IP_ASSET_READ on the entity. status filters to
// DUE, OVERDUE, PAID or WAIVED. Outstanding totals are per currency: no exchange rate is applied.
func (f *IPFeeHandler) RegisterFees(w http.ResponseWriter, r *http.Request) {
	principalID, ok := f.requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	status := r.URL.Query().Get("status")
	switch status {
	case "", "DUE", "OVERDUE", "PAID", "WAIVED":
	default:
		writeError(w, http.StatusBadRequest, "status must be DUE, OVERDUE, PAID or WAIVED")
		return
	}
	if err := f.authz.CheckAllowed(r.Context(), principalID, entity, actionIPRead); err != nil {
		f.writeAuthzErr(w, err)
		return
	}
	list, err := f.fees.ListRegisterFees(r.Context(), entity, status, f.today())
	if err != nil {
		f.feeErr(w, "failed to list fees", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"fees": list, "count": len(list), "outstanding_by_currency": domain.OutstandingByCurrency(list)})
}
