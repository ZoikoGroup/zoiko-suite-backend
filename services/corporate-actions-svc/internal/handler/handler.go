package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/authz"
	"zoiko.io/corporate-actions-svc/internal/boardresolutions"
	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/evidencereq"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// AuthZClient checks whether a principal is authorized to perform an action
// against authorization-svc. Implementations must fail closed.
type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// EvidenceReqClient verifies evidence sufficiency before a corporate action
// may be executed. Implementations must fail closed, same doctrine as
// AuthZClient.
type EvidenceReqClient interface {
	EvaluateSufficient(ctx context.Context, tenantID, legalEntityID, domainCode, actionType, correlationID, principalID string, artifacts []evidencereq.Artifact) error
}

const (
	actionCorporateActionCreate  = "CORPORATE_ACTION_CREATE"
	actionCorporateActionUpdate  = "CORPORATE_ACTION_UPDATE"
	actionCorporateActionExecute = "CORPORATE_ACTION_EXECUTE"
)

type Handler struct {
	store       store.Store
	authz       AuthZClient
	evidenceReq EvidenceReqClient
	resolutions ResolutionVerifier
	logger      *zap.Logger

	// contain and guard are Round 2 Q13 emergency containment; a nil guard refuses contained commands (default deny).
	contain       *containment.API
	tenantContain *containment.TenantAPI
	guard   containment.Guard

	// capGate is the L20 cap-table certification gate (G1); nil means ungated.
	capGate *capGate
}

// ResolutionVerifier checks a resolution_id against board-resolutions-svc.
// Implemented by boardresolutions.Client; stubbed in tests.
type ResolutionVerifier interface {
	VerifyPassedResolution(ctx context.Context, caller boardresolutions.Caller, resolutionID, legalEntityID string) error
}

func New(st store.Store, az AuthZClient, er EvidenceReqClient, rv ResolutionVerifier, logger *zap.Logger) *Handler {
	return &Handler{store: st, authz: az, evidenceReq: er, resolutions: rv, logger: logger}
}

// verifyResolution refuses a resolution_id that board-resolutions-svc cannot
// confirm as an existing, PASSED resolution of the same legal entity. It
// writes the error response itself and returns false when the write must stop:
//   - unknown id, other legal entity, or not PASSED -> 422 (the caller's input is wrong)
//   - board-resolutions-svc unreachable              -> 503 (fail closed)
func (h *Handler) verifyResolution(w http.ResponseWriter, r *http.Request, principalID, resolutionID, legalEntityID string) bool {
	caller := boardresolutions.Caller{
		TenantID:      middleware.GetTenantID(r.Context()),
		PrincipalID:   principalID,
		LegalEntityID: legalEntityID,
		CorrelationID: r.Header.Get("X-Correlation-ID"),
	}
	err := h.resolutions.VerifyPassedResolution(r.Context(), caller, resolutionID, legalEntityID)
	if err == nil {
		return true
	}
	switch {
	case errors.Is(err, boardresolutions.ErrResolutionNotFound),
		errors.Is(err, boardresolutions.ErrResolutionEntityMismatch),
		errors.Is(err, boardresolutions.ErrResolutionNotPassed):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.logger.Warn("board resolution could not be verified — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, boardresolutions.ErrServiceUnavailable.Error())
	}
	return false
}

// requirePrincipal extracts the calling principal from the X-Principal-Id
// header. If missing, it writes a 401 response and returns ok=false.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	return principalID, true
}

// writeAuthzErr maps an authz error to the appropriate HTTP response,
// failing closed on anything that isn't an explicit grant.
func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, authz.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "not authorized to perform this action")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
}

// writeEvidenceErr maps an evidence-requirements-svc error to the
// appropriate HTTP response, failing closed on anything ambiguous.
func (h *Handler) writeEvidenceErr(w http.ResponseWriter, err error) {
	if errors.Is(err, evidencereq.ErrEvidenceMissing) {
		writeError(w, http.StatusUnprocessableEntity, "required evidence is missing")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "evidence-requirements-svc unavailable")
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/corporate-actions", func(r chi.Router) {
		r.Post("/", h.CreateAction)
		r.Get("/", h.ListActions)
		r.Get("/{id}", h.GetAction)
		r.With(expectVersion).Put("/{id}", h.UpdateAction)
		r.With(expectVersion).Post("/{id}/execute", h.ExecuteAction)
	})
}

func (h *Handler) CreateAction(w http.ResponseWriter, r *http.Request) {
	tenantID := middleware.GetTenantID(r.Context())

	var req domain.CreateCorporateActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Title == "" || req.ActionType == "" || req.EffectiveDate == "" {
		writeError(w, http.StatusBadRequest, "title, action_type, and effective_date are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	// Attribution is pinned to the authenticated caller, not to whatever the
	// body says. created_by used to be stored verbatim from the request body,
	// which let a caller file under someone else's name and then execute their
	// own submission — defeating the SoD check that compares created_by against
	// the executing principal (Doc1 §12.3, ZoikoSuite build doctrine).
	if req.CreatedBy != "" && req.CreatedBy != principalID {
		writeError(w, http.StatusBadRequest, domain.ErrSelfAttributionMismatch.Error())
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionCorporateActionCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// A resolution_id is a claim of board authority: it must name a real,
	// PASSED resolution of this legal entity, verified upstream.
	if req.ResolutionID != "" && !h.verifyResolution(w, r, principalID, req.ResolutionID, req.LegalEntityID) {
		return
	}

	a := &domain.CorporateAction{
		TenantID:        tenantID,
		LegalEntityID:   req.LegalEntityID,
		Title:           req.Title,
		ActionType:      req.ActionType,
		Description:     req.Description,
		ResolutionID:    req.ResolutionID,
		EffectiveDate:   req.EffectiveDate,
		ValuationAmount: req.ValuationAmount,
		Currency:        req.Currency,
		EffectiveFrom:   req.EffectiveFrom,
		CreatedBy:       principalID, // always the authenticated caller, never the body value
	}

	ctx := announce(r.Context(), r, principalID, "corporate_action.created", pickAction)
	if err := h.store.CreateAction(ctx, a); err != nil {
		h.logger.Error("create corporate action failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to create corporate action")
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

func (h *Handler) GetAction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// Read routes require a principal: an unauthenticated caller must not
	// retrieve corporate-action records (previously unguarded).
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	a, err := h.store.GetAction(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrCorporateActionNotFound) {
			writeError(w, http.StatusNotFound, "corporate action not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get corporate action")
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h *Handler) ListActions(w http.ResponseWriter, r *http.Request) {
	// Read routes require a principal — previously unguarded.
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	actionType := r.URL.Query().Get("action_type")
	status := r.URL.Query().Get("status")
	actions, err := h.store.ListActions(r.Context(), legalEntityID, actionType, status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list corporate actions")
		return
	}
	if actions == nil {
		actions = []domain.CorporateAction{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"actions": actions, "total": len(actions)})
}

func (h *Handler) UpdateAction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	existing, err := h.store.GetAction(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrCorporateActionNotFound) {
			writeError(w, http.StatusNotFound, "corporate action not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch corporate action")
		return
	}

	// Lifecycle status guard: only PROPOSED actions are mutable. A record that
	// has been board-approved, executed, or cancelled is immutable — mutating
	// it would corrupt the audit trail. Previously, UpdateAction had no status
	// check at all, so EXECUTED records could be overwritten.
	if existing.Status != domain.ActionStatusProposed {
		writeError(w, http.StatusConflict, domain.ErrWrongLifecycleStatus.Error())
		return
	}

	var req domain.UpdateCorporateActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCorporateActionUpdate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if req.Title != "" {
		existing.Title = req.Title
	}
	if req.ActionType != "" {
		existing.ActionType = req.ActionType
	}
	if req.Description != "" {
		existing.Description = req.Description
	}
	if req.ResolutionID != "" {
		if !h.verifyResolution(w, r, principalID, req.ResolutionID, existing.LegalEntityID) {
			return
		}
		existing.ResolutionID = req.ResolutionID
	}
	if req.EffectiveDate != "" {
		existing.EffectiveDate = req.EffectiveDate
	}
	// Status is deliberately NOT accepted here: a caller must not be able to
	// set status to EXECUTED/BOARD_APPROVED via a plain PUT — that bypasses
	// ExecuteAction's SoD and evidence gates. Status transitions go through
	// their dedicated endpoints.
	if req.ValuationAmount > 0 {
		existing.ValuationAmount = req.ValuationAmount
	}
	if req.Currency != "" {
		existing.Currency = req.Currency
	}
	if req.EffectiveTo != nil {
		existing.EffectiveTo = req.EffectiveTo
	}

	ctx := announce(r.Context(), r, principalID, "corporate_action.updated", pickAction)
	if err := h.store.UpdateAction(ctx, existing); err != nil {
		if writeVersionConflict(w, err) {
			return
		}
		if errors.Is(err, domain.ErrCorporateActionNotFound) {
			writeError(w, http.StatusNotFound, "corporate action not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update corporate action")
		return
	}
	writeJSON(w, http.StatusOK, existing)
}

func (h *Handler) ExecuteAction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenantID := middleware.GetTenantID(r.Context())

	var req domain.ExecuteCorporateActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ExecutedBy == "" {
		writeError(w, http.StatusBadRequest, "executed_by is required")
		return
	}

	existing, err := h.store.GetAction(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrCorporateActionNotFound) {
			writeError(w, http.StatusNotFound, "corporate action not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch corporate action")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCorporateActionExecute); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// Segregation of Duties (docs/original_doc/zoiko_suite_doc1.txt §12.3):
	// a payment batch/corporate action creator may not approve or execute
	// their own submission.
	if existing.CreatedBy == principalID {
		writeError(w, http.StatusForbidden, domain.ErrSelfApprovalNotAllowed.Error())
		return
	}
	if !checkExpected(w, r, existing.RowVersion) {
		return
	}

	// No finalization path may skip required evidence states
	// (03-microservices.md §8.6). domain_code is the action's own type
	// (MERGER/ACQUISITION/SHARE_ISSUANCE/...) — real data already on the
	// record, not an invented dimension.
	//
	// correlationID must NOT default to the action's own ID:
	// evidence-requirements-svc's Evaluate is deliberately idempotent on
	// correlation_id (a genuine retry must replay, not re-evaluate) — a
	// fixed per-action fallback would make every retry-after-attaching-
	// evidence permanently replay the FIRST attempt's result (caught live
	// on the sibling board-resolutions-svc fix). Each call without a
	// caller-supplied X-Correlation-ID is a distinct real-world attempt,
	// not a retry — retries are exactly what the header is for.
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = "action-execute-" + uuid.New().String()
	}
	var artifacts []evidencereq.Artifact
	if req.DocumentVaultID != nil && *req.DocumentVaultID != "" {
		artifacts = append(artifacts, evidencereq.Artifact{
			EvidenceType: "SUPPORTING_DOCUMENT",
			ReferenceID:  *req.DocumentVaultID,
		})
	}
	if err := h.evidenceReq.EvaluateSufficient(r.Context(), tenantID, existing.LegalEntityID,
		string(existing.ActionType), actionCorporateActionExecute, correlationID, principalID, artifacts); err != nil {
		h.writeEvidenceErr(w, err)
		return
	}

	ctx := announceCorr(r.Context(), correlationID, principalID, "corporate_action.executed", pickAction)
	ctx, gateReq := h.withCapTableGate(ctx)
	a, err := h.store.ExecuteAction(ctx, id, &req)
	if err != nil {
		if h.writeGateErr(w, err) {
			return
		}
		switch {
		case errors.Is(err, domain.ErrVersionConflict):
			writeVersionConflict(w, err)
		case errors.Is(err, domain.ErrCorporateActionNotFound):
			writeError(w, http.StatusNotFound, "corporate action not found")
		case errors.Is(err, domain.ErrActionAlreadyExecuted):
			writeError(w, http.StatusConflict, "corporate action is already executed")
		default:
			writeError(w, http.StatusInternalServerError, "failed to execute corporate action")
		}
		return
	}
	h.logShadowGate(gateReq, a)

	writeJSON(w, http.StatusOK, a)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
