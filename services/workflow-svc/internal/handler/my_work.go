package handler

import (
	"errors"
	"net/http"
	"time"

	"zoiko.io/workflow-svc/internal/domain"
)

// ListMyWork handles GET /v1/workflows/mine — My Work → Tasks & Approvals
// (ZS-MW-TA-001 §7: /my-work/decisions, /my-work/requested,
// /my-work/decision-history).
//
//	view=decide     open workflows whose current stage waits on the caller (default)
//	view=requested  workflows the caller started
//	view=decided    workflows the caller decided on and did not start
//
// The rows are chosen by the caller's part in them, so the route needs a
// verified principal and tenant but no WORKFLOW_READ grant: it can only ever
// return the caller's own work, and each row is one the participant read
// rule (authorizeRead) already lets them open. Stages routed to a role are
// not listed: whether the caller holds the role is decided by
// authorization-svc when they act.
//
// Response: 200 {view, records, as_of, truncated} / 400 unknown view /
// 401 no principal / 503 store unavailable.
func (h *Handler) ListMyWork(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantScope, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	view := r.URL.Query().Get("view")
	if view == "" {
		view = domain.MyWorkDecide
	}
	if view != domain.MyWorkDecide && view != domain.MyWorkRequested && view != domain.MyWorkDecided {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":   "invalid_field",
			"field":   "view",
			"message": "view must be decide, requested or decided",
		})
		return
	}
	limit := getIntQuery(r, "limit", 100)
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}

	items, err := h.store.ListMyWork(r.Context(), domain.ListMyWorkParams{
		TenantID:    tenantScope,
		PrincipalID: principalID,
		View:        view,
		Limit:       limit,
	})
	if err != nil {
		if errors.Is(err, domain.ErrInvalidIdentifier) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "view"})
			return
		}
		writeStoreErr(w, r, h.log, err, correlationID, "ListMyWork")
		return
	}
	if items == nil {
		items = []*domain.MyWorkItem{}
	}

	writeJSON(w, r, http.StatusOK, map[string]any{
		"view":      view,
		"records":   items,
		"as_of":     time.Now().UTC().Format(time.RFC3339),
		"truncated": len(items) >= limit,
	})
}
