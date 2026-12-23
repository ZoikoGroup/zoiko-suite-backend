package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/evidencereq"
)

// Permissions added by the LEG-04 spec audit. Voting-side commands reuse RESOLUTION_VOTE: declaring a conflict and
// giving consent are what a voter does, so they need no new grant.
const (
	actionResolutionPropose        = "RESOLUTION_PROPOSE"
	actionResolutionAmendText      = "RESOLUTION_AMEND_TEXT"
	actionResolutionMinutesApprove = "RESOLUTION_MINUTES_APPROVE"
	actionResolutionExecute        = "RESOLUTION_EXECUTE"
	actionResolutionArchive        = "RESOLUTION_ARCHIVE"
)

func registerLifecycleRoutes(r chi.Router, h *Handler) {
	r.Post("/{id}/propose", h.ProposeResolution)
	r.Post("/{id}/amend-text", h.AmendResolutionText)
	r.Post("/{id}/consent", h.RecordConsent)
	r.Post("/{id}/conflicts", h.DeclareConflict)
	r.Post("/{id}/approve-minutes", h.ApproveMinutes)
	r.Post("/{id}/execute", h.ExecuteResolution)
	r.Post("/{id}/archive", h.ArchiveResolution)
	r.Get("/{id}/evidence", h.GetResolutionEvidence)
	r.Get("/{id}/voter-population", h.GetVoterRoster)
}

// loadAndAuthorize resolves the caller and tenant, loads the resolution and checks the permission on its entity.
func (h *Handler) loadAndAuthorize(w http.ResponseWriter, r *http.Request, action string) (id, principalID, tenantID string, res *domain.BoardResolution, ok bool) {
	id = chi.URLParam(r, "id")
	principalID, ok = h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	existing, err := h.store.GetResolution(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get resolution", err)
		return "", "", "", nil, false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", "", "", nil, false
	}
	return id, principalID, tenantID, existing, true
}

func (h *Handler) ProposeResolution(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionPropose)
	if !ok {
		return
	}
	var req domain.ProposeRequest
	// The body is optional: it only carries expected_version.
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, &req) {
			return
		}
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	h.stage(ctx, "resolution.proposed", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	res, err := h.store.ProposeResolution(ctx, id, principalID)
	if err != nil {
		h.writeStoreErr(w, "failed to propose resolution", err)
		return
	}
	h.settle(ctx, res)
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) AmendResolutionText(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionAmendText)
	if !ok {
		return
	}
	var req domain.AmendTextRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	h.stage(ctx, "resolution.text_amended", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"),
		func(v any) (any, bool) {
			p := v.([]any)
			return map[string]interface{}{"resolution": p[0], "votes_invalidated": p[1], "reason": req.Reason}, true
		})
	res, invalidated, err := h.store.AmendResolutionText(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to amend resolution text", err)
		return
	}
	h.settle(ctx, []any{res, invalidated})
	writeJSON(w, http.StatusOK, map[string]interface{}{"resolution": res, "votes_invalidated": invalidated})
}

// DeclareConflict records the caller's own conflict of interest. The declarant is always the authenticated principal.
func (h *Handler) DeclareConflict(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionVote)
	if !ok {
		return
	}
	var req domain.DeclareConflictRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	h.stage(r.Context(), "resolution.conflict_declared", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	c, err := h.store.DeclareConflict(r.Context(), id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to declare conflict", err)
		return
	}
	h.settle(r.Context(), c)
	writeJSON(w, http.StatusCreated, c)
}

func (h *Handler) ApproveMinutes(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionMinutesApprove)
	if !ok {
		return
	}
	var req domain.ApproveMinutesRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	if req.MinutesDocumentVaultID == "" {
		writeError(w, http.StatusBadRequest, "minutes_document_vault_id is required")
		return
	}
	h.stage(ctx, "resolution.minutes_approved", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	res, err := h.store.ApproveMinutes(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to approve minutes", err)
		return
	}
	h.settle(ctx, res)
	writeJSON(w, http.StatusOK, res)
}

// ExecuteResolution records that a passed resolution was executed (signed). It emits authorization evidence only; the
// target action is performed by its owning domain, never here.
func (h *Handler) ExecuteResolution(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionExecute)
	if !ok {
		return
	}
	var req domain.ExecuteResolutionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	if req.ExecutionDocumentVaultID == "" {
		writeError(w, http.StatusBadRequest, "execution_document_vault_id is required")
		return
	}
	if existing.CreatedBy == principalID {
		writeSelfApprovalRefused(w)
		return
	}
	// A stale expected version is refused before evidence is evaluated; the store re-checks it under the row lock.
	if err := domain.CheckExpectedVersion(ctx, existing.RowVersion); err != nil {
		h.writeStoreErr(w, "failed to execute resolution", err)
		return
	}
	// Execution may not skip required evidence (03-microservices.md 8.6). A fresh correlation id per attempt, as in
	// CloseVoting, so a retry after attaching evidence is re-evaluated rather than replayed.
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = "resolution-execute-" + uuid.New().String()
	}
	if err := h.evidenceReq.EvaluateSufficient(r.Context(), tenantID, existing.LegalEntityID,
		string(existing.Category), actionResolutionExecute, correlationID, principalID,
		[]evidencereq.Artifact{{EvidenceType: "SIGNED_RESOLUTION", ReferenceID: req.ExecutionDocumentVaultID}}); err != nil {
		h.writeEvidenceErr(w, err)
		return
	}
	h.stage(ctx, "resolution.executed", id, tenantID, existing.LegalEntityID, principalID, correlationID,
		func(v any) (any, bool) {
			return map[string]interface{}{"resolution": v, "authorization_evidence_only": true, "target_action_performed": false}, true
		})
	res, err := h.store.ExecuteResolution(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to execute resolution", err)
		return
	}
	h.settle(ctx, res)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"resolution": res, "authorization_evidence_only": true, "target_action_performed": false,
	})
}

func (h *Handler) ArchiveResolution(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionArchive)
	if !ok {
		return
	}
	var req domain.ArchiveRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	h.stage(ctx, "resolution.archived", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	res, err := h.store.ArchiveResolution(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to archive resolution", err)
		return
	}
	h.settle(ctx, res)
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) GetResolutionEvidence(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	ev, err := h.store.GetResolutionEvidence(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeStoreErr(w, "failed to get resolution evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, ev)
}
