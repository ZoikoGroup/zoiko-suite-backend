// Console surface (migration 000018, 30 Nov 2026): the controls that
// evidence an obligation, and an entity's clocks in one read for the
// Obligations console's KPI trends.
package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/authz"
	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/store"
)

// ControlLinkStore is the store surface the control-link routes need.
type ControlLinkStore interface {
	LinkControl(ctx context.Context, p domain.LinkControlParams) (*domain.ControlLink, error)
	ListControlLinks(ctx context.Context, obligationID string, liveOnly bool) ([]*domain.ControlLink, error)
	EndControlLink(ctx context.Context, p domain.EndControlLinkParams) (*domain.ControlLink, error)
}

// WithControlLinks enables the control-link routes. Without it they answer 503.
func (h *Handler) WithControlLinks(s ControlLinkStore) *Handler {
	h.links = s
	return h
}

func registerConsoleRoutes(r chi.Router, h *Handler) {
	r.Get("/v1/obligations/{obligation_id}/controls", h.ListControlLinks)
	r.Post("/v1/obligations/{obligation_id}/controls", h.LinkControl)
	r.Post("/v1/obligations/{obligation_id}/controls/{link_id}/end", h.EndControlLink)
	r.Get("/v1/obligation-clocks", h.ListEntityClocks)
	r.Get("/v1/obligation-calendar", h.ListCalendar)
}

func (h *Handler) linksReady(w http.ResponseWriter, r *http.Request) bool {
	if h.links == nil {
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "control_links_unavailable"})
		return false
	}
	return true
}

// ListControlLinks handles GET /v1/obligations/{obligation_id}/controls.
// ?live=true leaves out ended links.
func (h *Handler) ListControlLinks(w http.ResponseWriter, r *http.Request) {
	if !h.linksReady(w, r) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	o, ok := h.authorizeObligationRead(w, r, principalID)
	if !ok {
		return
	}
	live := false
	if v := r.URL.Query().Get("live"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "live"})
			return
		}
		live = b
	}
	out, err := h.links.ListControlLinks(r.Context(), o.ObligationID, live)
	if err != nil {
		h.writeStoreErr(w, r, "ListControlLinks: store unavailable", err)
		return
	}
	if out == nil {
		out = []*domain.ControlLink{}
	}
	writeJSON(w, r, http.StatusOK, out)
}

type linkControlRequest struct {
	ControlRef string `json:"control_ref"`
}

// LinkControl handles POST /v1/obligations/{obligation_id}/controls.
//
// Needs an Idempotency-Key and OBLIGATION_UPDATE on the obligation's legal
// entity. The control must exist in policy-svc (fail closed: 404 unknown,
// 503 policy-svc unavailable). A control already linked is 409. A retry with
// the same key and body answers 200 with the link the first call made.
func (h *Handler) LinkControl(w http.ResponseWriter, r *http.Request) {
	if !h.linksReady(w, r) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	key, ok := h.requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var req linkControlRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.ControlRef = strings.TrimSpace(req.ControlRef)
	if req.ControlRef == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "control_ref"})
		return
	}
	if len(req.ControlRef) > 128 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "control_ref", "detail": "control_ref is at most 128 characters"})
		return
	}
	obligationID := chi.URLParam(r, "obligation_id")
	o, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "LinkControl: lookup failed", err)
		return
	}
	if !h.authorize(w, r, principalID, o.LegalEntityID, authz.ActionObligationUpdate) {
		return
	}

	hash := store.ComputeRequestHash([]byte(obligationID + "|" + req.ControlRef))
	replayed, resourceID, resourceType, err := h.store.CheckIdempotencyKey(r.Context(), key, hash)
	if err != nil {
		h.writeStoreErr(w, r, "LinkControl: idempotency check failed", err)
		return
	}
	if replayed {
		if resourceType != "control_link" {
			writeJSON(w, r, http.StatusConflict, map[string]string{"error": "idempotency_key_conflict",
				"detail": "idempotency key already used for a different resource type"})
			return
		}
		links, err := h.links.ListControlLinks(r.Context(), obligationID, false)
		if err != nil {
			h.writeStoreErr(w, r, "LinkControl: replay lookup failed", err)
			return
		}
		for _, l := range links {
			if l.LinkID == resourceID {
				writeJSON(w, r, http.StatusOK, l)
				return
			}
		}
		h.writeStoreErr(w, r, "LinkControl: replayed link missing", domain.ErrControlLinkNotFound)
		return
	}

	control, err := h.policy.Resolve(r.Context(), req.ControlRef, correlationOf(r))
	switch {
	case err == nil:
	case errors.Is(err, domain.ErrControlNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "control_not_found", "control_ref": req.ControlRef,
			"detail": "policy-svc holds no control with this control_ref"})
		return
	case errors.Is(err, domain.ErrAuthorizationDenied):
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "forbidden",
			"detail": "policy-svc did not let the caller read this control"})
		return
	default:
		h.log.Error("control lookup failed — refusing the link", zap.String("control_ref", req.ControlRef), zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "policy_service_unavailable"})
		return
	}

	link, err := h.links.LinkControl(r.Context(), domain.LinkControlParams{
		ObligationID: obligationID, ControlRef: control.ControlRef, ControlTitle: control.Title,
		ActorPrincipalID: principalID, CorrelationID: correlationOf(r),
	})
	if err != nil {
		h.writeStoreErr(w, r, "LinkControl: store unavailable", err)
		return
	}
	if err := h.store.StoreIdempotencyKey(r.Context(), key, hash, link.LinkID, "control_link"); err != nil {
		h.log.Error("LinkControl: failed to store idempotency key", zap.String("link_id", link.LinkID), zap.Error(err))
	}
	w.Header().Set("Location", "/v1/obligations/"+obligationID+"/controls")
	writeJSON(w, r, http.StatusCreated, link)
}

type endControlLinkRequest struct {
	Reason string `json:"reason"`
}

// EndControlLink handles POST /v1/obligations/{obligation_id}/controls/{link_id}/end.
// A reason is required; ending an ended link is 409.
func (h *Handler) EndControlLink(w http.ResponseWriter, r *http.Request) {
	if !h.linksReady(w, r) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if _, ok := h.requireIdempotencyKey(w, r); !ok {
		return
	}
	var req endControlLinkRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "reason"})
		return
	}
	if len([]rune(req.Reason)) > 1000 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "reason", "detail": "reason is at most 1000 characters"})
		return
	}
	obligationID := chi.URLParam(r, "obligation_id")
	o, err := h.store.FindObligationByID(r.Context(), obligationID)
	if err != nil {
		h.writeStoreErr(w, r, "EndControlLink: lookup failed", err)
		return
	}
	if !h.authorize(w, r, principalID, o.LegalEntityID, authz.ActionObligationUpdate) {
		return
	}
	link, err := h.links.EndControlLink(r.Context(), domain.EndControlLinkParams{
		ObligationID: obligationID, LinkID: chi.URLParam(r, "link_id"), Reason: req.Reason,
		ActorPrincipalID: principalID, CorrelationID: correlationOf(r),
	})
	if err != nil {
		h.writeStoreErr(w, r, "EndControlLink: store unavailable", err)
		return
	}
	writeJSON(w, r, http.StatusOK, link)
}

// ListEntityClocks handles GET /v1/obligation-clocks?legal_entity_id=.
// Every clock of one legal entity, each resolved at now, oldest first, paged
// by cursor. OBLIGATION_READ on that entity.
func (h *Handler) ListEntityClocks(w http.ResponseWriter, r *http.Request) {
	if !h.clocksReady(w, r) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	q := r.URL.Query()
	entity := strings.TrimSpace(q.Get("legal_entity_id"))
	if entity == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field",
			"field": "legal_entity_id query parameter required for authorization"})
		return
	}
	if _, err := uuid.Parse(entity); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "legal_entity_id"})
		return
	}
	if !h.authorize(w, r, principalID, entity, authz.ActionObligationRead) {
		return
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}
	if offset != 0 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_offset", "detail": "clocks page by cursor only"})
		return
	}
	f := domain.ListClocksFilter{LegalEntityID: entity, Limit: limit}
	if v := q.Get("stored_state"); v != "" {
		if !domain.ClockStatuses[domain.ClockState(v)] {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "stored_state"})
			return
		}
		f.StoredState = domain.ClockState(v)
	}
	if c := q.Get("cursor"); c != "" {
		at, id, ok := decodeCursor(c)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "cursor",
				"detail": "cursor must be a next_cursor this endpoint returned"})
			return
		}
		f.AfterCreatedAt, f.AfterID = &at, id
	}
	list, err := h.clocks.store.ListClocks(r.Context(), f)
	if err != nil {
		h.writeClockErr(w, r, "ListEntityClocks failed", err)
		return
	}
	if list == nil {
		list = []*domain.Clock{}
	}
	now := h.clocks.now()
	for _, c := range list {
		c.Resolve(now)
	}
	if len(list) == limit {
		last := list[len(list)-1]
		next := encodeCursor(last.CreatedAt, last.ClockID)
		nq := r.URL.Query()
		nq.Set("cursor", next)
		w.Header().Set("X-Next-Cursor", next)
		w.Header().Set("Link", "<"+r.URL.Path+"?"+nq.Encode()+`>; rel="next"`)
	}
	writeJSON(w, r, http.StatusOK, list)
}
