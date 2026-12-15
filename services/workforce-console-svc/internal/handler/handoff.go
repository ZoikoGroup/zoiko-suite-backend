package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/store"
)

// HandoffStore is the handoff surface of the store. Kept separate from Store so
// the register's own handlers and tests do not grow with it.
type HandoffStore interface {
	CreateHandoff(ctx context.Context, req domain.CreateHandoffRequest, m store.Meta) (*domain.HandoffResult, error)
	GetHandoff(ctx context.Context, id string) (*domain.Handoff, error)
	ListHandoffs(ctx context.Context, f store.HandoffFilter) ([]domain.Handoff, error)
	Acknowledge(ctx context.Context, id string, req domain.AcknowledgeRequest, m store.Meta) (*domain.HandoffResult, error)
	RetryHandoff(ctx context.Context, id string, req domain.RetryRequest, m store.Meta) (*domain.HandoffResult, error)
	ListHandoffReceipts(ctx context.Context, handoffID string, afterSeq int64, limit int) ([]domain.HandoffReceipt, int64, error)
}

// WithHandoffs enables the handoff routes. A handler built without it serves the
// register only.
func (h *Handler) WithHandoffs(s HandoffStore) *Handler {
	h.handoffs = s
	return h
}

func registerHandoffRoutes(r chi.Router, h *Handler) {
	if h.handoffs == nil {
		return
	}
	r.Post("/handoffs", h.CreateHandoff)
	r.Get("/handoffs", h.ListHandoffs)
	r.Get("/handoffs/{id}", h.GetHandoff)
	r.Post("/handoffs/{id}/acknowledge", h.AcknowledgeHandoff)
	r.Post("/handoffs/{id}/retry", h.RetryHandoff)
	r.Get("/handoffs/{id}/audit", h.ListHandoffAudit)
}

// redactHandoff withholds the employee link from a PRIVILEGED handoff unless
// the caller may read privileged records.
func redactHandoff(h *domain.Handoff, privileged bool) {
	if h.PrivacyClass != domain.PrivacyPrivileged || privileged {
		return
	}
	h.EmployeeID = nil
	h.Redacted = true
}

func (h *Handler) loadHandoffAuthorized(w http.ResponseWriter, r *http.Request, principal, action string) (*domain.Handoff, bool) {
	ho, err := h.handoffs.GetHandoff(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.domainErr(w, err)
		return nil, false
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, ho.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, false
	}
	return ho, true
}

func (h *Handler) writeHandoffResult(w http.ResponseWriter, r *http.Request, principal string, status int, res *domain.HandoffResult) {
	redactHandoff(&res.Handoff, h.canSeePrivileged(r.Context(), principal, res.Handoff.LegalEntityID))
	writeJSON(w, status, res)
}

// ── POST /v1/workforce/handoffs ──────────────────────────────────────────────

func (h *Handler) CreateHandoff(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateHandoffRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	req.Destination = domain.Destination(strings.ToUpper(string(req.Destination)))
	req.ActionID = strings.TrimSpace(req.ActionID)
	if req.ActionID == "" || req.Version < 1 {
		writeError(w, http.StatusBadRequest, "missing_fields", "action_id and version are required")
		return
	}
	if !req.Destination.Valid() {
		writeError(w, http.StatusBadRequest, "invalid_destination", "destination is not a known consumer")
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	meta, ok := h.meta(w, r, principal)
	if !ok {
		return
	}
	// Authorize on the entity the action belongs to, with the same read rule
	// the register applies, before anything is written.
	a, err := h.store.GetAction(r.Context(), req.ActionID)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	for _, action := range []string{domain.ActionView, domain.ActionHandoffCreate} {
		if err := h.authz.CheckAllowed(r.Context(), principal, a.LegalEntityID, action); err != nil {
			h.writeAuthzErr(w, err)
			return
		}
	}
	res, err := h.handoffs.CreateHandoff(r.Context(), req, meta)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	status := http.StatusCreated
	if res.Replayed {
		status = http.StatusOK
	}
	h.writeHandoffResult(w, r, principal, status, res)
}

// ── GET /v1/workforce/handoffs ───────────────────────────────────────────────

type handoffListResponse struct {
	Items []domain.Handoff `json:"items"`
}

func (h *Handler) ListHandoffs(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := store.HandoffFilter{
		EntityID: strings.TrimSpace(q.Get("entity_id")),
		ActionID: strings.TrimSpace(q.Get("action_id")),
		State:    domain.HandoffState(strings.ToUpper(q.Get("state"))),
	}
	if f.EntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "entity_id is required")
		return
	}
	if f.State != "" && !f.State.Valid() {
		writeError(w, http.StatusBadRequest, "invalid_state", "state is not a known handoff state")
		return
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 200")
			return
		}
		f.Limit = n
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, f.EntityID, domain.ActionHandoffView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	items, err := h.handoffs.ListHandoffs(r.Context(), f)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	privileged := h.canSeePrivileged(r.Context(), principal, f.EntityID)
	for i := range items {
		redactHandoff(&items[i], privileged)
	}
	if items == nil {
		items = []domain.Handoff{}
	}
	writeJSON(w, http.StatusOK, handoffListResponse{Items: items})
}

// ── GET /v1/workforce/handoffs/{id} ──────────────────────────────────────────

func (h *Handler) GetHandoff(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	ho, ok := h.loadHandoffAuthorized(w, r, principal, domain.ActionHandoffView)
	if !ok {
		return
	}
	redactHandoff(ho, h.canSeePrivileged(r.Context(), principal, ho.LegalEntityID))
	writeJSON(w, http.StatusOK, ho)
}

// ── POST /v1/workforce/handoffs/{id}/acknowledge ─────────────────────────────

// AcknowledgeHandoff records the consumer's answer. It needs its own grant,
// held by the consumer's service identity: HR staff asking for a handoff cannot
// answer it, and the service also refuses the requester answering their own.
func (h *Handler) AcknowledgeHandoff(w http.ResponseWriter, r *http.Request) {
	var req domain.AcknowledgeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	req.Outcome = domain.Outcome(strings.ToUpper(string(req.Outcome)))
	req.ReasonCode = strings.TrimSpace(req.ReasonCode)
	if err := domain.ValidateAcknowledge(req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_acknowledgement", err.Error())
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	meta, ok := h.meta(w, r, principal)
	if !ok {
		return
	}
	ho, ok := h.loadHandoffAuthorized(w, r, principal, domain.ActionHandoffAcknowledge)
	if !ok {
		return
	}
	res, err := h.handoffs.Acknowledge(r.Context(), ho.HandoffID, req, meta)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	h.writeHandoffResult(w, r, principal, http.StatusOK, res)
}

// ── POST /v1/workforce/handoffs/{id}/retry ───────────────────────────────────

func (h *Handler) RetryHandoff(w http.ResponseWriter, r *http.Request) {
	var req domain.RetryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		writeError(w, http.StatusBadRequest, "missing_fields", "expected_version is required")
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	meta, ok := h.meta(w, r, principal)
	if !ok {
		return
	}
	ho, ok := h.loadHandoffAuthorized(w, r, principal, domain.ActionHandoffCreate)
	if !ok {
		return
	}
	res, err := h.handoffs.RetryHandoff(r.Context(), ho.HandoffID, req, meta)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	h.writeHandoffResult(w, r, principal, http.StatusOK, res)
}

// ── GET /v1/workforce/handoffs/{id}/audit ────────────────────────────────────

type handoffAuditResponse struct {
	Items      []domain.HandoffReceipt `json:"items"`
	NextCursor string                  `json:"next_cursor,omitempty"`
}

func (h *Handler) ListHandoffAudit(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	ho, ok := h.loadHandoffAuthorized(w, r, principal, domain.ActionHandoffView)
	if !ok {
		return
	}
	var after int64
	if c := r.URL.Query().Get("cursor"); c != "" {
		n, err := strconv.ParseInt(c, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor is not valid")
			return
		}
		after = n
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 200")
			return
		}
		limit = n
	}
	items, next, err := h.handoffs.ListHandoffReceipts(r.Context(), ho.HandoffID, after, limit)
	if err != nil {
		h.domainErr(w, err)
		return
	}
	out := handoffAuditResponse{Items: items}
	if out.Items == nil {
		out.Items = []domain.HandoffReceipt{}
	}
	if next > 0 {
		out.NextCursor = strconv.FormatInt(next, 10)
	}
	writeJSON(w, http.StatusOK, out)
}
