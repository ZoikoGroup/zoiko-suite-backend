package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payroll-exceptions-svc/internal/domain"
	svcmiddleware "zoiko.io/payroll-exceptions-svc/internal/middleware"
)

const maxAssigneeLen = 255

// parseTriage validates the optional assignee and deadline. It returns a message for the
// first problem, or "" when they are acceptable. A deadline is a date (YYYY-MM-DD, taken as
// the end of that day in UTC) or an RFC 3339 timestamp. An empty value means "not set".
func parseTriage(assignee, due string) (*string, *time.Time, string) {
	a := optTrim(assignee)
	if a != nil && len(*a) > maxAssigneeLen {
		return nil, nil, "assignee must be at most 255 characters"
	}
	d := strings.TrimSpace(due)
	if d == "" {
		return a, nil, ""
	}
	if t, err := time.Parse("2006-01-02", d); err == nil {
		end := t.Add(24*time.Hour - time.Second).UTC()
		return a, &end, ""
	}
	if t, err := time.Parse(time.RFC3339, d); err == nil {
		u := t.UTC()
		return a, &u, ""
	}
	return nil, nil, "due_at must be a date (YYYY-MM-DD) or an RFC 3339 timestamp"
}

// optTrim maps blank to nil so an absent value is stored as NULL, never as an empty string.
func optTrim(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// ── POST /v1/payroll-exceptions/{id}/assign ──────────────────────────────────────

// AssignException sets the owner and deadline of an unresolved exception. It needs the
// same permission as resolving one: whoever may decide an exception may triage it.
func (h *Handler) AssignException(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.AssignExceptionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	assignee, dueAt, msg := parseTriage(req.Assignee, req.DueAt)
	if msg != "" {
		writeError(w, http.StatusBadRequest, "invalid_triage", msg)
		return
	}
	if assignee == nil {
		writeError(w, http.StatusBadRequest, "missing_fields", "assignee is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	exc, err := h.store.GetException(r.Context(), id)
	if errors.Is(err, domain.ErrExceptionNotFound) {
		writeError(w, http.StatusNotFound, "exception_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("failed to fetch exception for assignment", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	legalEntityID := "GLOBAL"
	if exc.EmployeeID != nil && *exc.EmployeeID != "" {
		tenantID := svcmiddleware.TenantFromContext(r.Context())
		var resolveOK bool
		legalEntityID, resolveOK = h.resolveEmployeeEntity(w, r, tenantID, principalID, *exc.EmployeeID)
		if !resolveOK {
			return
		}
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionExceptionResolve); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if err := h.store.AssignException(r.Context(), id, *assignee, dueAt); err != nil {
		if errors.Is(err, domain.ErrAlreadyResolved) {
			writeError(w, http.StatusConflict, "already_resolved", err.Error())
			return
		}
		h.log.Error("failed to assign exception", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	exc.Assignee, exc.DueAt, exc.Status = assignee, dueAt, "IN_REVIEW"
	writeJSON(w, http.StatusOK, exc)
}
