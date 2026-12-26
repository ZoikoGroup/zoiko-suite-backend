package handler

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligation-tracking-svc/internal/contracts"
	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/retention"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// WithExt enables the LEG-07 completion routes (evidence, due schedule, overdue-critical, contract map).
func (h *Handler) WithExt(ext store.ExtStore) *Handler { h.ext = ext; return h }

// WithContracts sets the checker used to refuse activation from a contract that is not executed. nil means NOT_CHECKED.
func (h *Handler) WithContracts(c contracts.Checker) *Handler { h.contracts = c; return h }

// WithRequireEvidence makes Complete refuse until COMPLETION evidence is recorded. Off by default.
// WithHoldChecker sets the legal-hold source consulted (record-only) when a dispute is withdrawn. nil means NOT_CONNECTED.
func (h *Handler) WithHoldChecker(c retention.Checker) *Handler { h.holds = c; return h }

func (h *Handler) WithRequireEvidence(on bool) *Handler { h.requireEvidence = on; return h }

func registerExt(r chi.Router, h *Handler) {
	r.Get("/v1/obligations/due-schedule", h.DueSchedule)
	r.Get("/v1/obligations/overdue-critical", h.OverdueCritical)
	r.Get("/v1/obligations/by-contract/{contract_id}", h.ContractObligationMap)
	r.Post("/v1/obligations/{id}/evidence", h.RecordEvidence)
	r.Get("/v1/obligations/{id}/evidence", h.GetEvidence)
}

// DueSchedule serves GET /v1/obligations/due-schedule?legal_entity_id=&window_days=.
func (h *Handler) DueSchedule(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	days := 0
	if v := r.URL.Query().Get("window_days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 366 {
			writeCoded(w, http.StatusBadRequest, "invalid_request", "window_days must be 1 to 366")
			return
		}
		days = n
	}
	out, err := h.ext.GetDueSchedule(r.Context(), r.URL.Query().Get("legal_entity_id"), days, time.Now())
	if err != nil {
		h.writeLifecycleErr(w, "failed to build due schedule", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// OverdueCritical serves GET /v1/obligations/overdue-critical: open HIGH/CRITICAL obligations past due.
func (h *Handler) OverdueCritical(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	out, err := h.ext.GetOverdueCritical(r.Context(), r.URL.Query().Get("legal_entity_id"), time.Now())
	if err != nil {
		h.writeLifecycleErr(w, "failed to list overdue critical obligations", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"obligations": out, "count": len(out)})
}

// ContractObligationMap serves GET /v1/obligations/by-contract/{contract_id}.
func (h *Handler) ContractObligationMap(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	out, err := h.ext.GetContractObligationMap(r.Context(), chi.URLParam(r, "contract_id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to build contract obligation map", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// RecordEvidence serves POST /v1/obligations/{id}/evidence. Evidence is append-only.
func (h *Handler) RecordEvidence(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.RecordEvidenceRequest
	var ok bool
	if r, ok = h.bindWrite(w, r, &req); !ok {
		return
	}
	if err := req.Validate(); err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RecordedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationUpdate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	e, err := h.ext.RecordEvidence(auditCtx(r, principalID), id, req)
	if err != nil {
		h.writeLifecycleErr(w, "failed to record evidence", err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

// GetEvidence serves GET /v1/obligations/{id}/evidence.
func (h *Handler) GetEvidence(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	out, err := h.ext.GetEvidence(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to read evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
