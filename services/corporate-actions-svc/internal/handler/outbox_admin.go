package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/store"
)

// Parked outbox events. After outbox.MaxPublishAttempts failed deliveries the relay parks an event; an operator who
// has fixed the cause puts it back here. Authorization is per legal entity like every other route of this service, so
// both routes name or resolve the entity the event belongs to. Route shape: jurisdiction-rules-svc /v1/admin/outbox.
const (
	actionOutboxParkedRead   = "OUTBOX_PARKED_READ"
	actionOutboxEventRequeue = "OUTBOX_EVENT_REQUEUE"
)

// OutboxAdminHandler serves the parked-event list and the requeue.
type OutboxAdminHandler struct {
	*Handler
	outbox store.OutboxAdminStore
}

func NewOutboxAdminHandler(base *Handler, s store.OutboxAdminStore) *OutboxAdminHandler {
	return &OutboxAdminHandler{Handler: base, outbox: s}
}

func RegisterOutboxAdminRoutes(r chi.Router, h *OutboxAdminHandler) {
	r.Get("/v1/admin/outbox/parked", h.ListParked)
	r.Post("/v1/admin/outbox/{outbox_event_id}/requeue", h.Requeue)
}

// ListParked returns the parked events of one legal entity, oldest first: OUTBOX_PARKED_READ on that entity.
func (h *OutboxAdminHandler) ListParked(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionOutboxParkedRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	list, err := h.outbox.ListParkedOutboxEvents(r.Context(), entity, limit, offset)
	if err != nil {
		h.logger.Error("failed to list parked outbox events", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to list parked outbox events")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"parked": list, "count": len(list)})
}

type requeueRequest struct {
	Reason      string `json:"reason"`
	EvidenceRef string `json:"evidence_ref"`
}

// Requeue puts one parked event back in the relay's queue: OUTBOX_EVENT_REQUEUE on the event's legal entity. A
// reason is required and the requeue is recorded append-only.
//
//	200 -> the recorded requeue
//	400 -> reason missing
//	403 -> not authorized for the event's entity
//	404 -> no such event (or another tenant's)
//	409 -> the event is not parked
//	422 -> the event names no legal entity, so it cannot be authorized
func (h *OutboxAdminHandler) Requeue(w http.ResponseWriter, r *http.Request) {
	var req requeueRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "reason is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "outbox_event_id")
	entity, err := h.outbox.OutboxEventEntity(r.Context(), id)
	if err != nil {
		h.outboxErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionOutboxEventRequeue); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	x, err := h.outbox.RequeueOutboxEvent(r.Context(), id, req.Reason, req.EvidenceRef, principalID)
	if err != nil {
		h.outboxErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, x)
}

func (h *OutboxAdminHandler) outboxErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrOutboxEventNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrOutboxEventNotParked):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrOutboxEventNoEntity):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.logger.Error("outbox admin failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "outbox admin request failed")
	}
}
