package handler

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

// Action types for the variation routes. Applying a variation is a write to the
// contract and is authorised as CONTRACT_AMEND.
const (
	actionVariationPropose = "CONTRACT_VARIATION_PROPOSE"
	actionVariationDecide  = "CONTRACT_VARIATION_DECIDE"
)

// WithRequireApprovedVariation makes direct amendment of an effective contract
// refuse: changes must go through propose, approve (by someone else), apply.
// Off by default, so existing callers keep working.
func (h *Handler) WithRequireApprovedVariation(on bool) *Handler {
	h.requireVariation = on
	return h
}

// ProposeVariation records a proposed change to an EFFECTIVE contract. It does
// not change the contract.
func (h *Handler) ProposeVariation(w http.ResponseWriter, r *http.Request) {
	contractID := chi.URLParam(r, "id")
	var req domain.ProposeVariationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.ProposedBy) {
		return
	}
	existing, err := h.store.GetContract(r.Context(), contractID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionVariationPropose); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	v, err := h.store.CreateVariation(r.Context(), &req, contractID, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to propose variation", err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

// ListVariations returns every variation for the contract.
func (h *Handler) ListVariations(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	contractID := chi.URLParam(r, "id")
	if _, err := h.store.GetContract(r.Context(), contractID); err != nil {
		h.writeLifecycleErr(w, "failed to get contract", err)
		return
	}
	vs, err := h.store.ListVariations(r.Context(), contractID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to list variations", err)
		return
	}
	if vs == nil {
		vs = []domain.Variation{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"variations": vs, "total": len(vs)})
}

// decideVariation builds the handler for approve, reject or withdraw. Approve
// and reject need CONTRACT_VARIATION_DECIDE; withdraw is the proposer's own act
// and needs CONTRACT_VARIATION_PROPOSE. Segregation of duties is enforced by
// the store under lock.
func (h *Handler) decideVariation(decision domain.VariationDecision) http.HandlerFunc {
	action := actionVariationDecide
	if decision == domain.VariationDecisionWithdraw {
		action = actionVariationPropose
	}
	return func(w http.ResponseWriter, r *http.Request) {
		contractID := chi.URLParam(r, "id")
		variationID := chi.URLParam(r, "variation_id")

		var req domain.DecideVariationRequest
		if r.ContentLength != 0 {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeError(w, http.StatusBadRequest, "invalid request body")
				return
			}
		}
		principalID, ok := h.requirePrincipal(w, r)
		if !ok {
			return
		}
		if !requireActor(w, principalID, req.DecidedBy) {
			return
		}
		existing, err := h.store.GetContract(r.Context(), contractID)
		if err != nil {
			h.writeLifecycleErr(w, "failed to fetch contract", err)
			return
		}
		if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, action); err != nil {
			h.writeAuthzErr(w, err)
			return
		}
		v, err := h.store.DecideVariation(r.Context(), contractID, variationID, decision, req.Note, auditOf(r, principalID))
		if err != nil {
			h.writeLifecycleErr(w, "failed to decide variation", err)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
}

// ApplyVariation writes an approved variation to the contract.
func (h *Handler) ApplyVariation(w http.ResponseWriter, r *http.Request) {
	contractID := chi.URLParam(r, "id")
	variationID := chi.URLParam(r, "variation_id")

	var req struct {
		AppliedBy string `json:"applied_by"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.AppliedBy) {
		return
	}
	existing, err := h.store.GetContract(r.Context(), contractID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionContractAmend); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	c, v, err := h.store.ApplyVariation(r.Context(), contractID, variationID, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to apply variation", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"contract": c, "variation": v})
}
