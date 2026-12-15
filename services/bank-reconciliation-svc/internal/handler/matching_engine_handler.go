package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-04b: the matching engine's exact passes (CTO directive D4). A run pinned
// to matching rules is matched only by this workflow: the legacy
// caller-candidate route refuses it. The engine decides from the run's frozen
// populations and the pinned rules; the caller supplies nothing but the run.

// MatchingEngineStore is what the BR-04b route needs from persistence.
type MatchingEngineStore interface {
	RunMatchingEngine(ctx context.Context, tenantID, runID, preparer, correlationID string) (*domain.EngineRunResult, error)
}

// WithMatchingEngine enables the engine route (BANKREC_MATCHING_ENGINE). Unset,
// the route answers 404 and no engine runs.
func (h *Handler) WithMatchingEngine(s MatchingEngineStore) *Handler {
	h.engine = s
	return h
}

// RunMatchingEngine — POST /v1/reconciliation-runs/{run_id}/run-matching.
// Requires BANKREC_MATCH on the run's legal entity (the same grant as matching
// by hand) and an Idempotency-Key. The caller becomes the matches' preparer;
// the executor is the service's own identity. 200 with what this call
// recorded: unique matches (CONFIRMED by a key rule, PROPOSED by an
// amount-and-date rule for an independent checker) and the lines set aside as
// ambiguous or duplicate. A second run records nothing.
func (h *Handler) RunMatchingEngine(w http.ResponseWriter, r *http.Request) {
	if h.engine == nil {
		writeError(w, http.StatusNotFound, "matching_engine_not_enabled", "the matching engine is not enabled")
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
	if h.engineIdentity != "" && principalID == h.engineIdentity {
		writeError(w, http.StatusForbidden, "engine_identity_cannot_prepare", domain.ErrEngineMatchInvalid.Error())
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeRulesErr(w, "RunMatchingEngine/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionMatch); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	res, err := h.engine.RunMatchingEngine(r.Context(), tenantID, runID, principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrEngineIdentityNotConfigured):
			h.log.Error("RunMatchingEngine: engine identity not configured; failing closed")
			writeError(w, http.StatusServiceUnavailable, "engine_identity_not_configured", "")
		case errors.Is(err, domain.ErrRunPopulationNotFrozen):
			writeError(w, http.StatusConflict, "population_not_frozen", err.Error())
		case errors.Is(err, domain.ErrRunInvalidTransition):
			writeError(w, http.StatusConflict, "run_not_matchable", err.Error())
		case errors.Is(err, domain.ErrEngineMatchInvalid):
			writeError(w, http.StatusUnprocessableEntity, "engine_match_invalid", err.Error())
		default:
			h.writeRulesErr(w, "RunMatchingEngine", err)
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}
