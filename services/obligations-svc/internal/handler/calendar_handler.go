package handler

import (
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"zoiko.io/obligations-svc/internal/authz"
	"zoiko.io/obligations-svc/internal/domain"
)

// CalendarStore is the optional clock read the corporate obligation calendar needs. It is asserted on the clock
// store at request time, so a store without it answers 503 rather than a wrong list.
type CalendarStore interface {
	ListCalendar(ctx ctxT, f domain.CalendarFilter, now time.Time) ([]*domain.Clock, error)
}

// parseCalendarTime reads a date (YYYY-MM-DD, taken as midnight UTC) or an RFC 3339 instant. dateOnly reports which.
func parseCalendarTime(s string) (t time.Time, dateOnly, ok bool) {
	if d, err := time.Parse("2006-01-02", s); err == nil {
		return d, true, true
	}
	if i, err := time.Parse(time.RFC3339, s); err == nil {
		return i.UTC(), false, true
	}
	return time.Time{}, false, false
}

// ListCalendar handles GET /v1/obligation-calendar?legal_entity_id=. It lists one legal entity's clocks by due
// instant, each resolved at now. view=upcoming or view=overdue narrows to running clocks before or after their
// due instant. from is inclusive; to is inclusive when it is a date and exclusive when it is an instant.
// OBLIGATION_READ on the entity.
func (h *Handler) ListCalendar(w http.ResponseWriter, r *http.Request) {
	if !h.clocksReady(w, r) {
		return
	}
	cal, ok := h.clocks.store.(CalendarStore)
	if !ok {
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "calendar_unavailable"})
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
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_offset", "detail": "the calendar pages by cursor only"})
		return
	}
	f := domain.CalendarFilter{LegalEntityID: entity, Limit: limit}
	switch v := q.Get("view"); v {
	case "", domain.CalendarViewUpcoming, domain.CalendarViewOverdue:
		f.View = v
	default:
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "view",
			"detail": "view must be upcoming or overdue"})
		return
	}
	if v := q.Get("clock_class"); v != "" {
		if !domain.ClockClasses[domain.ClockClass(v)] {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "clock_class"})
			return
		}
		f.ClockClass = domain.ClockClass(v)
	}
	if v := q.Get("from"); v != "" {
		t, _, ok := parseCalendarTime(v)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "from"})
			return
		}
		f.DueFrom = &t
	}
	if v := q.Get("to"); v != "" {
		t, dateOnly, ok := parseCalendarTime(v)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "to"})
			return
		}
		if dateOnly {
			t = t.AddDate(0, 0, 1) // the whole of that day
		}
		f.DueBefore = &t
	}
	if f.DueFrom != nil && f.DueBefore != nil && !f.DueBefore.After(*f.DueFrom) {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "to",
			"detail": "to must be after from"})
		return
	}
	if c := q.Get("cursor"); c != "" {
		at, id, ok := decodeCursor(c)
		if !ok {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "cursor",
				"detail": "cursor must be a next_cursor this endpoint returned"})
			return
		}
		f.AfterDueAt, f.AfterID = &at, id
	}
	now := h.clocks.now()
	list, err := cal.ListCalendar(r.Context(), f, now)
	if err != nil {
		h.writeClockErr(w, r, "ListCalendar failed", err)
		return
	}
	if list == nil {
		list = []*domain.Clock{}
	}
	for _, c := range list {
		c.Resolve(now)
	}
	if len(list) == limit {
		last := list[len(list)-1]
		next := encodeCursor(last.DueAt, last.ClockID)
		nq := r.URL.Query()
		nq.Set("cursor", next)
		w.Header().Set("X-Next-Cursor", next)
		w.Header().Set("Link", "<"+r.URL.Path+"?"+nq.Encode()+`>; rel="next"`)
	}
	writeJSON(w, r, http.StatusOK, list)
}
