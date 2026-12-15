package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// ── GET /v1/match-groups/{match_group_id} ────────────────────────────────────
//
// GetMatch (Banking spec BNK-05 queries; BR-03a): one BankMatchGroup with its
// bank side, its book side and their amounts, how it was made, who proposed
// and decided it, and (if reversed) who reversed it and why. Tenant-scoped like
// the service's other reads (read authorization is BR-09).
func (h *Handler) GetMatchGroup(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	g, err := h.store.GetMatchGroup(r.Context(), tenantID, chi.URLParam(r, "match_group_id"))
	if err != nil {
		if errors.Is(err, domain.ErrMatchGroupNotFound) {
			writeError(w, http.StatusNotFound, "match_group_not_found", "")
			return
		}
		h.writeStoreErr(w, "GetMatchGroup", err)
		return
	}
	setETag(w, g.Version)
	writeJSON(w, http.StatusOK, g)
}

// ── GET /v1/match-groups?statement_line_id=|journal_id=|transaction_id= ─────
//
// Every group (any status, newest first) holding that line or counterpart: its
// whole match history, including rejected proposals and reversed matches.
func (h *Handler) ListMatchGroups(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	for k := range q {
		if k != "statement_line_id" && k != "journal_id" && k != "transaction_id" {
			writeError(w, http.StatusBadRequest, "unknown_parameter", k)
			return
		}
	}
	f := domain.MatchGroupFilter{StatementLineID: q.Get("statement_line_id"), JournalID: q.Get("journal_id"), TransactionID: q.Get("transaction_id")}
	groups, err := h.store.ListMatchGroups(r.Context(), tenantID, f)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidMatchGroupFilter) {
			writeError(w, http.StatusBadRequest, "invalid_filter", err.Error())
			return
		}
		h.writeStoreErr(w, "ListMatchGroups", err)
		return
	}
	writeJSON(w, http.StatusOK, groups)
}
