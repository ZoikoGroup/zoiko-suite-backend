package handler

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

func splitUpper(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.ToUpper(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func intParam(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		writeCoded(w, http.StatusBadRequest, "invalid_"+name, name+" must be a non-negative integer")
		return 0, false
	}
	return n, true
}

func boolParam(w http.ResponseWriter, r *http.Request, name string) (bool, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return false, true
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_"+name, name+" must be true or false")
		return false, false
	}
	return b, true
}

func dateParam(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return "", true
	}
	if _, err := time.Parse(domain.DateLayout, v); err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_"+name, name+" must be a date, YYYY-MM-DD")
		return "", false
	}
	return v, true
}

// parseObligationFilter reads and validates the list filters, writing a 400 and
// returning false on any invalid value rather than ignoring it.
func parseObligationFilter(w http.ResponseWriter, r *http.Request) (domain.ObligationFilter, bool) {
	q := r.URL.Query()
	f := domain.ObligationFilter{
		LegalEntityID: q.Get("legal_entity_id"),
		SourceID:      q.Get("source_id"),
	}
	for _, s := range splitUpper(q.Get("status")) {
		st := domain.ObligationStatus(s)
		if !st.Valid() {
			writeCoded(w, http.StatusBadRequest, "invalid_status", "unknown status: "+s)
			return f, false
		}
		f.Statuses = append(f.Statuses, st)
	}
	if st := strings.ToUpper(strings.TrimSpace(q.Get("source_type"))); st != "" {
		if !domain.SourceType(st).Valid() {
			writeCoded(w, http.StatusBadRequest, "invalid_source_type", "source_type must be CONTRACT or CLAUSE")
			return f, false
		}
		f.SourceType = st
	}
	if rl := strings.ToUpper(strings.TrimSpace(q.Get("risk_level"))); rl != "" {
		if !domain.RiskLevel(rl).Valid() {
			writeCoded(w, http.StatusBadRequest, "invalid_risk_level", "unknown risk_level: "+rl)
			return f, false
		}
		f.RiskLevel = domain.RiskLevel(rl)
	}
	var ok bool
	if f.DueBefore, ok = dateParam(w, r, "due_before"); !ok {
		return f, false
	}
	if f.DueAfter, ok = dateParam(w, r, "due_after"); !ok {
		return f, false
	}
	if f.Overdue, ok = boolParam(w, r, "overdue"); !ok {
		return f, false
	}
	if f.OpenOnly, ok = boolParam(w, r, "open"); !ok {
		return f, false
	}
	if f.Limit, ok = intParam(w, r, "limit"); !ok {
		return f, false
	}
	if f.Offset, ok = intParam(w, r, "offset"); !ok {
		return f, false
	}
	return f, true
}

// ListObligations serves GET /v1/obligations with filters and pagination.
// "total" is the number matching the filters, not the page size.
func (h *Handler) ListObligations(w http.ResponseWriter, r *http.Request) {
	// Read routes require an authenticated principal.
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	f, ok := parseObligationFilter(w, r)
	if !ok {
		return
	}
	obligations, total, err := h.store.ListObligations(r.Context(), f)
	if err != nil {
		h.writeLifecycleErr(w, "failed to list obligations", err)
		return
	}
	if obligations == nil {
		obligations = []domain.Obligation{}
	}
	limit := f.Limit
	if limit <= 0 {
		limit = domain.DefaultListLimit
	}
	if limit > domain.MaxListLimit {
		limit = domain.MaxListLimit
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"obligations": obligations, "total": total, "limit": limit, "offset": f.Offset,
	})
}

// ObligationSummary serves GET /v1/obligations/summary. source_id narrows it to
// one contract; due_window_days sets the "due soon" window (default 30).
func (h *Handler) ObligationSummary(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	days, ok := intParam(w, r, "due_window_days")
	if !ok {
		return
	}
	q := r.URL.Query()
	sum, err := h.store.SummarizeObligations(r.Context(), q.Get("legal_entity_id"), q.Get("source_id"), days, time.Now())
	if err != nil {
		h.writeLifecycleErr(w, "failed to summarise obligations", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// maxRollupSourceIDs bounds source_ids to one register page.
const maxRollupSourceIDs = 200

// ObligationRollup serves GET /v1/obligations/rollup: one row per source (per
// contract when source_type=CONTRACT) with open and overdue counts, the next due
// date and the highest open risk.
func (h *Handler) ObligationRollup(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	q := r.URL.Query()
	st := strings.ToUpper(strings.TrimSpace(q.Get("source_type")))
	if st != "" && !domain.SourceType(st).Valid() {
		writeCoded(w, http.StatusBadRequest, "invalid_source_type", "source_type must be CONTRACT or CLAUSE")
		return
	}
	var ids []string
	for _, id := range strings.Split(q.Get("source_ids"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) > maxRollupSourceIDs {
		writeCoded(w, http.StatusBadRequest, "too_many_source_ids", "source_ids accepts at most 200 ids")
		return
	}
	rows, err := h.store.RollupBySource(r.Context(), q.Get("legal_entity_id"), st, ids, time.Now())
	if err != nil {
		h.writeLifecycleErr(w, "failed to roll up obligations", err)
		return
	}
	if rows == nil {
		rows = []domain.SourceRollup{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"rollup": rows, "total": len(rows)})
}
