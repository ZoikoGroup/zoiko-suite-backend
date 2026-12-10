package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-04c: freezing the candidate window the date-tolerance pass reads (D4.4).
// The window comes from general-ledger-svc, is checked against what the run's
// pinned tolerance asked for, and is stored as evidence beside (never inside)
// the as-of book population.

// CandidateWindowStore is what the BR-04c routes need from persistence.
type CandidateWindowStore interface {
	CandidateWindowSpec(ctx context.Context, tenantID, runID string) (*domain.CandidateWindowSpec, error)
	GetCandidateWindow(ctx context.Context, tenantID, runID string) (*domain.CandidateWindowSummary, error)
	FreezeCandidateWindow(ctx context.Context, tenantID, runID, principal, correlationID string, w *domain.CandidateWindow) (*domain.CandidateWindowSummary, bool, error)
}

// WithCandidateWindows enables the window routes (BANKREC_MATCHING_ENGINE).
func (h *Handler) WithCandidateWindows(s CandidateWindowStore) *Handler {
	h.windows = s
	return h
}

func (h *Handler) windowsEnabled(w http.ResponseWriter) bool {
	if h.windows == nil {
		writeError(w, http.StatusNotFound, "matching_engine_not_enabled", "the matching engine is not enabled")
		return false
	}
	return true
}

func (h *Handler) writeWindowErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, domain.ErrCandidateWindowNotNeeded):
		writeError(w, http.StatusConflict, "candidate_window_not_needed", err.Error())
	case errors.Is(err, domain.ErrCandidateWindowNotFrozen):
		writeError(w, http.StatusNotFound, "candidate_window_not_frozen", err.Error())
	case errors.Is(err, domain.ErrCandidateWindowSourceMissing):
		writeError(w, http.StatusServiceUnavailable, "window_source_unavailable", err.Error())
	case errors.Is(err, domain.ErrCandidateWindowIntegrity):
		h.log.Error(op + ": stored window failed its hash check")
		writeError(w, http.StatusInternalServerError, "candidate_window_integrity", "")
	case errors.Is(err, domain.ErrRunPopulationNotFrozen):
		writeError(w, http.StatusConflict, "population_not_frozen", err.Error())
	case errors.Is(err, domain.ErrRunMatchingRulesNotPinned):
		writeError(w, http.StatusNotFound, "matching_rules_not_pinned", err.Error())
	default:
		h.writeRulesErr(w, op, err)
	}
}

// FreezeCandidateWindow — POST /v1/reconciliation-runs/{run_id}/freeze-candidate-window.
// Needs an Idempotency-Key and BANKREC_RUN on the run's entity. 201 when frozen now,
// 200 with the stored window on a repeat (frozen evidence is never replaced).
func (h *Handler) FreezeCandidateWindow(w http.ResponseWriter, r *http.Request) {
	if !h.windowsEnabled(w) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeWindowErr(w, "FreezeCandidateWindow/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Already frozen: return it without reading the ledger again.
	if sum, err := h.windows.GetCandidateWindow(r.Context(), tenantID, runID); err == nil {
		writeJSON(w, http.StatusOK, sum)
		return
	} else if !errors.Is(err, domain.ErrCandidateWindowNotFrozen) {
		h.writeWindowErr(w, "FreezeCandidateWindow/Get", err)
		return
	}
	spec, err := h.windows.CandidateWindowSpec(r.Context(), tenantID, runID)
	if err != nil {
		h.writeWindowErr(w, "FreezeCandidateWindow/Spec", err)
		return
	}
	src, ok := h.book.(bookpop.WindowSource)
	if !ok {
		h.writeWindowErr(w, "FreezeCandidateWindow", domain.ErrCandidateWindowSourceMissing)
		return
	}
	win, err := src.FetchWindow(r.Context(), bookpop.WindowQuery{
		TenantID: tenantID, PrincipalID: principalID, LegalEntityID: spec.LegalEntityID, CashAccountCode: spec.CashAccountCode,
		DateFrom: spec.DateFrom, DateTo: spec.DateTo, CorrelationID: r.Header.Get("X-Correlation-ID"),
	})
	if err != nil {
		h.writeFreezeErr(w, err)
		return
	}
	sum, created, err := h.windows.FreezeCandidateWindow(r.Context(), tenantID, runID, principalID, r.Header.Get("X-Correlation-ID"), win)
	if err != nil {
		h.writeFreezeErr(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, sum)
}

// GetCandidateWindow — GET /v1/reconciliation-runs/{run_id}/candidate-window.
func (h *Handler) GetCandidateWindow(w http.ResponseWriter, r *http.Request) {
	if !h.windowsEnabled(w) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeWindowErr(w, "GetCandidateWindow/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	sum, err := h.windows.GetCandidateWindow(r.Context(), tenantID, runID)
	if err != nil {
		h.writeWindowErr(w, "GetCandidateWindow", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
