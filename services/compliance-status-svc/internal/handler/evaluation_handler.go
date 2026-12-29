package handler

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/compliance-status-svc/internal/domain"
	"zoiko.io/compliance-status-svc/internal/middleware"
	"zoiko.io/compliance-status-svc/internal/store"
)

// Evaluations from obligation counts and the gap register, beside the Doc 04
// §13.1 ComplianceStatus record. Routes (registered in RegisterRoutes):
//
//	POST /v1/compliance-status/evaluate              evaluate from counts (upsert per entity/jurisdiction/domain)
//	GET  /v1/compliance-status/evaluations           list evaluations
//	GET  /v1/compliance-status/evaluations/{id}      one evaluation
//	POST /v1/compliance-status/gaps                  log a gap
//	GET  /v1/compliance-status/gaps                  list gaps
//	POST /v1/compliance-status/gaps/{id}/resolve     resolve a gap (not by the principal who logged it)
//
// Every write is authorized against authorization-svc before it happens and
// fails closed; every read is authorized for its scope.

const (
	actionComplianceStatusEvaluate = "COMPLIANCE_STATUS_EVALUATE"
	actionComplianceGapCreate      = "COMPLIANCE_GAP_CREATE"
	actionComplianceGapResolve     = "COMPLIANCE_GAP_RESOLVE"
	actionComplianceGapRead        = "COMPLIANCE_GAP_READ"
)

// Stable error codes for the actor and segregation-of-duties refusals.
const (
	codeActorMismatch       = "actor_mismatch"
	codeSegregationOfDuties = "segregation_of_duties"
)

// evaluationStore is the store's evaluation half, or a 501 when the store
// given to New does not implement it (unit-test fakes of Store).
func (h *Handler) evaluationStore(w http.ResponseWriter) (store.EvaluationStore, bool) {
	if h.evals == nil {
		writeError(w, http.StatusNotImplemented, "evaluations and gaps are not available on this store")
		return nil, false
	}
	return h.evals, true
}

func eventMeta(r *http.Request, principalID string) store.EventMeta {
	return store.EventMeta{ActorID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID")}
}

// authorizeRead requires a principal (401) holding action for scope (403 on
// deny, 503 when authorization-svc is unreachable).
func (h *Handler) authorizeRead(w http.ResponseWriter, r *http.Request, scope, action string) bool {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, scope, action); err != nil {
		h.writeAuthzErr(w, err)
		return false
	}
	return true
}

// listScope is the legal entity a list is filtered to, or the tenant when it
// spans entities.
func listScope(r *http.Request) string {
	if le := r.URL.Query().Get("legal_entity_id"); le != "" {
		return le
	}
	return middleware.GetTenantID(r.Context())
}

func (h *Handler) Evaluate(w http.ResponseWriter, r *http.Request) {
	st, ok := h.evaluationStore(w)
	if !ok {
		return
	}
	var req domain.EvaluateComplianceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.LegalEntityID == "" || req.JurisdictionID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id and jurisdiction_id are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionComplianceStatusEvaluate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// The actor is the authenticated principal: an absent created_by is
	// filled from it, a different one is refused.
	if req.CreatedBy != "" && req.CreatedBy != principalID {
		writeCoded(w, http.StatusForbidden, codeActorMismatch, "created_by must be the authenticated principal (X-Principal-Id)")
		return
	}

	c := &domain.ComplianceHealth{
		TenantID:             middleware.GetTenantID(r.Context()),
		LegalEntityID:        req.LegalEntityID,
		JurisdictionID:       req.JurisdictionID,
		DomainName:           req.DomainName,
		TotalObligations:     req.TotalObligations,
		FulfilledObligations: req.FulfilledObligations,
		PendingObligations:   req.PendingObligations,
		OverdueObligations:   req.OverdueObligations,
		OpenExceptions:       req.OpenExceptions,
		Notes:                req.Notes,
		EffectiveFrom:        req.EffectiveFrom,
		CreatedBy:            principalID,
	}
	if err := st.Evaluate(r.Context(), c, eventMeta(r, principalID)); err != nil {
		h.logger.Error("evaluate compliance failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to evaluate compliance status")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) GetEvaluation(w http.ResponseWriter, r *http.Request) {
	st, ok := h.evaluationStore(w)
	if !ok {
		return
	}
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	c, err := st.GetEvaluationByID(r.Context(), chi.URLParam(r, "status_id"))
	if err != nil {
		if errors.Is(err, domain.ErrStatusRecordNotFound) {
			writeError(w, http.StatusNotFound, "compliance status record not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get compliance status record")
		return
	}
	if !h.authorizeRead(w, r, c.LegalEntityID, actionComplianceStatusRead) {
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) ListEvaluations(w http.ResponseWriter, r *http.Request) {
	st, ok := h.evaluationStore(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	if !h.authorizeRead(w, r, listScope(r), actionComplianceStatusRead) {
		return
	}
	records, err := st.ListEvaluations(r.Context(), q.Get("legal_entity_id"), q.Get("jurisdiction_id"), q.Get("domain_name"), q.Get("status"))
	if err != nil {
		h.logger.Error("list compliance evaluations failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to list compliance status records")
		return
	}
	if records == nil {
		records = []domain.ComplianceHealth{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"compliance_status_records": records,
		"total":                     len(records),
	})
}

func (h *Handler) CreateGap(w http.ResponseWriter, r *http.Request) {
	st, ok := h.evaluationStore(w)
	if !ok {
		return
	}
	var req domain.CreateGapRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.LegalEntityID == "" || req.JurisdictionID == "" || req.DomainName == "" || req.GapType == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id, jurisdiction_id, domain_name, and gap_type are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionComplianceGapCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	g := &domain.ComplianceGap{
		TenantID:        middleware.GetTenantID(r.Context()),
		LegalEntityID:   req.LegalEntityID,
		JurisdictionID:  req.JurisdictionID,
		DomainName:      req.DomainName,
		GapType:         req.GapType,
		Severity:        req.Severity,
		SourceReference: req.SourceReference,
		Description:     req.Description,
		RemediationPlan: req.RemediationPlan,
	}
	if err := st.CreateGap(r.Context(), g, eventMeta(r, principalID)); err != nil {
		h.logger.Error("create compliance gap failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to log compliance gap")
		return
	}
	writeJSON(w, http.StatusCreated, g)
}

func (h *Handler) ListGaps(w http.ResponseWriter, r *http.Request) {
	st, ok := h.evaluationStore(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	if !h.authorizeRead(w, r, listScope(r), actionComplianceGapRead) {
		return
	}
	gaps, err := st.ListGaps(r.Context(), q.Get("legal_entity_id"), q.Get("domain_name"), q.Get("severity"), q.Get("status"))
	if err != nil {
		h.logger.Error("list compliance gaps failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to list compliance gaps")
		return
	}
	if gaps == nil {
		gaps = []domain.ComplianceGap{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"compliance_gaps": gaps,
		"total":           len(gaps),
	})
}

func (h *Handler) ResolveGap(w http.ResponseWriter, r *http.Request) {
	st, ok := h.evaluationStore(w)
	if !ok {
		return
	}
	id := chi.URLParam(r, "gap_id")
	var req domain.ResolveGapRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := st.GetGapByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrGapNotFound) {
			writeError(w, http.StatusNotFound, "compliance gap not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to resolve compliance gap")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionComplianceGapResolve); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Segregation of duties: the principal who logged the gap may not
	// resolve it. Re-checked by the store under the row lock.
	if existing.CreatedBy != nil && *existing.CreatedBy == principalID {
		writeCoded(w, http.StatusForbidden, codeSegregationOfDuties, domain.ErrSegregationOfDuties.Error())
		return
	}
	g, err := st.ResolveGap(r.Context(), id, &req, eventMeta(r, principalID))
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrGapNotFound):
			writeError(w, http.StatusNotFound, "compliance gap not found")
		case errors.Is(err, domain.ErrGapAlreadyResolved):
			writeError(w, http.StatusConflict, "compliance gap is already resolved")
		case errors.Is(err, domain.ErrSegregationOfDuties):
			writeCoded(w, http.StatusForbidden, codeSegregationOfDuties, domain.ErrSegregationOfDuties.Error())
		default:
			h.logger.Error("resolve compliance gap failed", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "failed to resolve compliance gap")
		}
		return
	}
	writeJSON(w, http.StatusOK, g)
}

// writeCoded is writeError plus a stable machine-readable code.
func writeCoded(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}
