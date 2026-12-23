package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

// meetingActions maps each route suffix to the command, the permission checked on the meeting's legal entity and the
// event published.
var meetingActions = []struct {
	Path   string
	Action domain.MeetingAction
	Perm   string
	Event  string
}{
	{"start", domain.MeetingActionStart, "MEETING_START", "meeting.started"},
	{"adjourn", domain.MeetingActionAdjourn, "MEETING_ADJOURN", "meeting.adjourned"},
	{"resume", domain.MeetingActionResume, "MEETING_RESUME", "meeting.resumed"},
	{"cancel", domain.MeetingActionCancel, "MEETING_CANCEL", "meeting.cancelled"},
	{"complete", domain.MeetingActionComplete, "MEETING_COMPLETE", "meeting.completed"},
}

func registerMeetingTransitionRoutes(r chi.Router, h *Handler) {
	for _, a := range meetingActions {
		a := a
		r.Post("/{id}/"+a.Path, func(w http.ResponseWriter, req *http.Request) { h.transitionMeeting(w, req, a.Action, a.Perm, a.Event) })
	}
	r.Get("/{id}/transitions", h.ListMeetingTransitions)
}

func (h *Handler) transitionMeeting(w http.ResponseWriter, r *http.Request, action domain.MeetingAction, perm, event string) {
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	var req domain.MeetingTransitionRequest
	// A body is optional for every action but cancel; an empty one decodes as no reason.
	if r.ContentLength != 0 {
		if !decodeJSON(w, r, &req) {
			return
		}
	}
	if err := req.Validate(action); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	existing, err := h.store.GetMeeting(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get meeting", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, perm); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	h.stage(ctx, event, id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	m, err := h.store.TransitionMeeting(ctx, id, action, principalID, req)
	if err != nil {
		h.writeMeetingTransitionErr(w, err)
		return
	}
	h.settle(ctx, m)
	writeJSON(w, http.StatusOK, m)
}

func (h *Handler) ListMeetingTransitions(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	ts, err := h.store.ListMeetingTransitions(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeStoreErr(w, "failed to list meeting transitions", err)
		return
	}
	if ts == nil {
		ts = []domain.MeetingTransition{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"transitions": ts, "total": len(ts)})
}

// writeMeetingTransitionErr answers the two caller mistakes of this feature precisely: an illegal move is a 409 (the
// state moved on or never allowed it), a missing cancel reason a 422.
func (h *Handler) writeMeetingTransitionErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrMeetingTransitionNotAllowed):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrMeetingReasonRequired):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.writeStoreErr(w, "failed to change meeting status", err)
	}
}
