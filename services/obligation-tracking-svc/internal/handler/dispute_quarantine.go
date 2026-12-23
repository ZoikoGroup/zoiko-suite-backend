package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// Supervised reconciliation of QUARANTINED dispute cases (migration 000012). Proposing a mapping and approving it are two
// separate protected commands with their own real actions, registered deny-by-default by access-control migration 000093
// and never in one role template: the right to propose is not the right to approve. Rejecting a proposal is the checker's
// decision and uses the approve action.
const (
	actionQuarantineReconcilePropose = "OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSE"
	actionQuarantineReconcileApprove = "OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE"
	// actionQuarantineRead guards the quarantine list (deny by default; registered by the access-control migration).
	actionQuarantineRead = "OBLIGATION_DISPUTE_QUARANTINE_READ"
)

// quarantine returns the reconciliation store behind the dispute store, or nil when it does not provide one.
func (h *Handler) quarantine() store.QuarantineStore {
	q, _ := h.disputes.(store.QuarantineStore)
	return q
}

func registerQuarantine(r chi.Router, h *Handler) {
	if h.quarantine() == nil {
		return
	}
	r.Get("/v1/obligation-dispute-quarantine", h.ListQuarantinedDisputes)
	r.Post("/v1/obligation-disputes/{dispute_id}/quarantine-reconciliations", h.ProposeQuarantineReconciliation)
	r.Post("/v1/obligation-disputes/{dispute_id}/quarantine-reconciliations/{reconciliation_id}/approve", h.ApproveQuarantineReconciliation)
	r.Post("/v1/obligation-disputes/{dispute_id}/quarantine-reconciliations/{reconciliation_id}/reject", h.RejectQuarantineReconciliation)
}

// ListQuarantinedDisputes serves GET /v1/obligation-dispute-quarantine (read only).
func (h *Handler) ListQuarantinedDisputes(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, r.URL.Query().Get("legal_entity_id"), actionQuarantineRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	limit, ok := intParam(w, r, "limit")
	if !ok {
		return
	}
	offset, ok := intParam(w, r, "offset")
	if !ok {
		return
	}
	if limit <= 0 {
		limit = domain.DefaultListLimit
	}
	if limit > domain.MaxListLimit {
		limit = domain.MaxListLimit
	}
	out, total, err := h.quarantine().ListQuarantinedDisputes(r.Context(), r.URL.Query().Get("reconciliation_status"), limit, offset)
	if err != nil {
		h.writeLifecycleErr(w, "failed to list quarantined disputes", err)
		return
	}
	if out == nil {
		out = []domain.QuarantinedDispute{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"quarantined_disputes": out, "count": len(out), "total": total, "limit": limit, "offset": offset})
}

// quarantineCommand is the shared shape of the three commands: bind (case row_version as expected_version), validate,
// require the version (428), look the case up for its legal entity, authorize the action, then run.
func (h *Handler) quarantineCommand(w http.ResponseWriter, r *http.Request, req any, bodyActor func() string, validate func() error, action string, okStatus int,
	run func(r *http.Request, principalID, disputeID string) (*domain.QuarantineReconciliation, error)) {
	id := chi.URLParam(r, "dispute_id")
	var ok bool
	if r, ok = bindDisputeWrite(w, r, req); !ok {
		return
	}
	if err := validate(); err != nil {
		h.writeLifecycleErr(w, "invalid quarantine reconciliation command", err)
		return
	}
	if _, present := store.ExpectedDisputeVersionFrom(r.Context()); !present {
		h.writeLifecycleErr(w, "expected_version required", domain.ErrExpectedVersionRequired)
		return
	}
	existing, err := h.disputes.GetDispute(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch dispute", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok || !requireActor(w, principalID, bodyActor()) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	rec, err := run(r, principalID, id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to reconcile quarantined dispute", err)
		return
	}
	writeJSON(w, okStatus, rec)
}

// ProposeQuarantineReconciliation serves POST /v1/obligation-disputes/{dispute_id}/quarantine-reconciliations.
func (h *Handler) ProposeQuarantineReconciliation(w http.ResponseWriter, r *http.Request) {
	var req domain.ProposeQuarantineReconciliationRequest
	h.quarantineCommand(w, r, &req, func() string { return req.ProposedBy }, func() error { return req.Validate() }, actionQuarantineReconcilePropose, http.StatusCreated,
		func(r *http.Request, p, id string) (*domain.QuarantineReconciliation, error) {
			return h.quarantine().ProposeQuarantineReconciliation(auditCtx(r, p), id, req)
		})
}

// ApproveQuarantineReconciliation serves POST .../quarantine-reconciliations/{reconciliation_id}/approve.
func (h *Handler) ApproveQuarantineReconciliation(w http.ResponseWriter, r *http.Request) {
	var req domain.DecideQuarantineReconciliationRequest
	h.quarantineCommand(w, r, &req, func() string { return req.DecidedBy }, func() error { return req.Validate(false) }, actionQuarantineReconcileApprove, http.StatusOK,
		func(r *http.Request, p, id string) (*domain.QuarantineReconciliation, error) {
			return h.quarantine().ApproveQuarantineReconciliation(auditCtx(r, p), id, chi.URLParam(r, "reconciliation_id"), req)
		})
}

// RejectQuarantineReconciliation serves POST .../quarantine-reconciliations/{reconciliation_id}/reject.
func (h *Handler) RejectQuarantineReconciliation(w http.ResponseWriter, r *http.Request) {
	var req domain.DecideQuarantineReconciliationRequest
	h.quarantineCommand(w, r, &req, func() string { return req.DecidedBy }, func() error { return req.Validate(true) }, actionQuarantineReconcileApprove, http.StatusOK,
		func(r *http.Request, p, id string) (*domain.QuarantineReconciliation, error) {
			return h.quarantine().RejectQuarantineReconciliation(auditCtx(r, p), id, chi.URLParam(r, "reconciliation_id"), req)
		})
}
