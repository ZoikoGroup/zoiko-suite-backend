package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-04a: matching rule sets, their versions, and pinning a run to them.
// Governance only: there is deliberately no endpoint that records a match
// under a rule. RecordEngineMatch is reached only by the service's own
// matching engine (BR-04b), under the service's own identity, so no caller can
// mark a group AUTOMATIC or supply an executing identity.

// Actions checked against authorization-svc. Publishing and approving are
// separate grants (maker-checker is also enforced in the store and the
// database, so a principal holding both still cannot approve their own rules).
const (
	actionRulesManage  = "BANKREC_MATCHING_RULES_MANAGE"
	actionRulesApprove = "BANKREC_MATCHING_RULES_APPROVE"
)

// MatchingRulesStore is what the BR-04a routes need from persistence.
type MatchingRulesStore interface {
	CreateMatchingRuleSet(ctx context.Context, tenantID, principal, correlationID string, req domain.CreateMatchingRuleSetRequest) (*domain.MatchingRuleSet, *domain.MatchingRuleVersion, error)
	CreateMatchingRuleVersion(ctx context.Context, tenantID, ruleSetID, principal, correlationID string, req domain.CreateMatchingRuleVersionRequest) (*domain.MatchingRuleVersion, error)
	ApproveMatchingRuleVersion(ctx context.Context, tenantID, ruleSetID string, version int64, principal, correlationID string) (*domain.MatchingRuleVersion, error)
	GetMatchingRuleSet(ctx context.Context, tenantID, ruleSetID string) (*domain.MatchingRuleSet, []domain.MatchingRuleVersion, error)
	BindMatchingRules(ctx context.Context, tenantID, runID, principal, correlationID string, req domain.BindMatchingRulesRequest) (*domain.RunMatchingPin, bool, error)
	GetRunMatchingPin(ctx context.Context, tenantID, runID string) (*domain.RunMatchingPin, error)
}

// WithMatchingRules sets the rule-set store. Unset, the routes answer 503
// rather than pretend.
func (h *Handler) WithMatchingRules(s MatchingRulesStore) *Handler {
	h.rules = s
	return h
}

func registerMatchingRuleRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/matching-rule-sets", func(r chi.Router) {
		r.Post("/", h.idempotent(h.CreateMatchingRuleSet))
		r.Get("/{rule_set_id}", h.GetMatchingRuleSet)
		r.Post("/{rule_set_id}/versions", h.idempotent(h.CreateMatchingRuleVersion))
		r.Post("/{rule_set_id}/versions/{version}/approve", h.idempotent(h.ApproveMatchingRuleVersion))
	})
	r.Post("/v1/reconciliation-runs/{run_id}/bind-matching-rules", h.BindMatchingRules)
	r.Get("/v1/reconciliation-runs/{run_id}/matching-pin", h.GetRunMatchingPin)
}

// rulesCaller does the checks every BR-04a route starts with.
func (h *Handler) rulesCaller(w http.ResponseWriter, r *http.Request) (tenantID, principalID string, ok bool) {
	if h.rules == nil {
		h.log.Error("matching rules store not configured; failing closed")
		writeError(w, http.StatusServiceUnavailable, "matching_rules_unavailable", "")
		return "", "", false
	}
	if tenantID, ok = h.requireTenant(w, r); !ok {
		return "", "", false
	}
	if principalID, ok = h.requirePrincipal(w, r); !ok {
		return "", "", false
	}
	return tenantID, principalID, true
}

func (h *Handler) writeRulesErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidMatchingRules):
		writeError(w, http.StatusBadRequest, "invalid_matching_rules", err.Error())
	case errors.Is(err, domain.ErrMatchingRuleSetExists):
		writeError(w, http.StatusConflict, "rule_set_exists", err.Error())
	case errors.Is(err, domain.ErrMatchingRuleSetNotFound):
		writeError(w, http.StatusNotFound, "rule_set_not_found", "")
	case errors.Is(err, domain.ErrMatchingRuleVersionNotFound):
		writeError(w, http.StatusNotFound, "rule_version_not_found", "")
	case errors.Is(err, domain.ErrMatchingRuleVersionConflict):
		writeError(w, http.StatusConflict, "version_conflict", err.Error())
	case errors.Is(err, domain.ErrMatchingRuleVersionApproved):
		writeError(w, http.StatusConflict, "version_already_approved", err.Error())
	case errors.Is(err, domain.ErrMatchingRuleSelfApproval):
		writeError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, domain.ErrMatchingRuleBackdated):
		writeError(w, http.StatusUnprocessableEntity, "effective_from_backdated", err.Error())
	case errors.Is(err, domain.ErrNoEffectiveMatchingRules):
		writeError(w, http.StatusUnprocessableEntity, "no_effective_rules", err.Error())
	case errors.Is(err, domain.ErrMatchingRulesEntityMismatch):
		writeError(w, http.StatusForbidden, "entity_scope_mismatch", err.Error())
	case errors.Is(err, domain.ErrRunMatchingRulesPinned):
		writeError(w, http.StatusConflict, "run_already_pinned", err.Error())
	case errors.Is(err, domain.ErrRunNotPinnable):
		writeError(w, http.StatusConflict, "run_not_pinnable", err.Error())
	case errors.Is(err, domain.ErrRuleResolutionChanged):
		writeError(w, http.StatusConflict, "rules_changed_retry", err.Error())
	case errors.Is(err, domain.ErrRunNotFound):
		writeError(w, http.StatusNotFound, "run_not_found", "")
	case errors.Is(err, domain.ErrRunMatchingRulesNotPinned):
		writeError(w, http.StatusNotFound, "matching_rules_not_pinned", err.Error())
	case errors.Is(err, domain.ErrToleranceNotConfigured):
		writeError(w, http.StatusUnprocessableEntity, "tolerance_not_configured", err.Error())
	case errors.Is(err, domain.ErrToleranceContextNotPermitted):
		writeError(w, http.StatusUnprocessableEntity, "tolerance_context_not_permitted", err.Error())
	case errors.Is(err, domain.ErrToleranceUnsupportedBasis):
		writeError(w, http.StatusUnprocessableEntity, "tolerance_basis_unsupported", err.Error())
	case errors.Is(err, domain.ErrToleranceUnavailable):
		h.log.Error(op+": financial-control unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "tolerance_unavailable", err.Error())
	case errors.Is(err, domain.ErrToleranceIntegrity), errors.Is(err, domain.ErrMatchingPinInvalid):
		h.log.Error(op+": tolerance answer failed verification", zap.Error(err))
		writeError(w, http.StatusBadGateway, "tolerance_integrity", err.Error())
	case errors.Is(err, domain.ErrMatchingRulesIntegrity):
		h.log.Error(op+": stored rules failed their digest check", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "matching_rules_integrity", "")
	default:
		h.writeStoreErr(w, op, err)
	}
}

// ruleSetEntity loads a set (verifying its versions) and authorizes the
// principal for action on its legal entity.
func (h *Handler) authorizeRuleSet(w http.ResponseWriter, r *http.Request, tenantID, principalID, ruleSetID, action string) (*domain.MatchingRuleSet, bool) {
	set, _, err := h.rules.GetMatchingRuleSet(r.Context(), tenantID, ruleSetID)
	if err != nil {
		h.writeRulesErr(w, "authorizeRuleSet", err)
		return nil, false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, set.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, false
	}
	return set, true
}

// CreateMatchingRuleSet publishes a rule set with its first version, a draft.
func (h *Handler) CreateMatchingRuleSet(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateMatchingRuleSetRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, principalID, ok := h.rulesCaller(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(req.LegalEntityID) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionRulesManage); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	set, version, err := h.rules.CreateMatchingRuleSet(r.Context(), tenantID, principalID, r.Header.Get("X-Correlation-ID"), req)
	if err != nil {
		h.writeRulesErr(w, "CreateMatchingRuleSet", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"rule_set": set, "version": version})
}

// GetMatchingRuleSet returns a rule set and every version.
func (h *Handler) GetMatchingRuleSet(w http.ResponseWriter, r *http.Request) {
	tenantID, principalID, ok := h.rulesCaller(w, r)
	if !ok {
		return
	}
	set, versions, err := h.rules.GetMatchingRuleSet(r.Context(), tenantID, chi.URLParam(r, "rule_set_id"))
	if err != nil {
		h.writeRulesErr(w, "GetMatchingRuleSet", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, set.LegalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rule_set": set, "versions": versions})
}

// CreateMatchingRuleVersion publishes a new draft version.
func (h *Handler) CreateMatchingRuleVersion(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateMatchingRuleVersionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, principalID, ok := h.rulesCaller(w, r)
	if !ok {
		return
	}
	if req.BasedOnVersion == nil {
		writeError(w, http.StatusBadRequest, "missing_field", "based_on_version")
		return
	}
	id := chi.URLParam(r, "rule_set_id")
	if _, ok := h.authorizeRuleSet(w, r, tenantID, principalID, id, actionRulesManage); !ok {
		return
	}
	v, err := h.rules.CreateMatchingRuleVersion(r.Context(), tenantID, id, principalID, r.Header.Get("X-Correlation-ID"), req)
	if err != nil {
		h.writeRulesErr(w, "CreateMatchingRuleVersion", err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

// ApproveMatchingRuleVersion approves a draft: by a principal other than its
// creator, once.
func (h *Handler) ApproveMatchingRuleVersion(w http.ResponseWriter, r *http.Request) {
	tenantID, principalID, ok := h.rulesCaller(w, r)
	if !ok {
		return
	}
	n, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
	if err != nil || n < 1 {
		writeError(w, http.StatusBadRequest, "invalid_request", "version must be a positive integer")
		return
	}
	id := chi.URLParam(r, "rule_set_id")
	if _, ok := h.authorizeRuleSet(w, r, tenantID, principalID, id, actionRulesApprove); !ok {
		return
	}
	v, err := h.rules.ApproveMatchingRuleVersion(r.Context(), tenantID, id, n, principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.writeRulesErr(w, "ApproveMatchingRuleVersion", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// BindMatchingRules pins the rules in effect today (and the governed tolerance
// they reference) to a DRAFT run, once. 201 when pinned now, 200 when the run
// already holds the same pin.
func (h *Handler) BindMatchingRules(w http.ResponseWriter, r *http.Request) {
	var req domain.BindMatchingRulesRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, principalID, ok := h.rulesCaller(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(req.RuleSetID) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "rule_set_id")
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeRulesErr(w, "BindMatchingRules/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	pin, created, err := h.rules.BindMatchingRules(r.Context(), tenantID, runID, principalID, r.Header.Get("X-Correlation-ID"), req)
	if err != nil {
		h.writeRulesErr(w, "BindMatchingRules", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, pin)
}

// GetRunMatchingPin returns the matching configuration a run is pinned to.
func (h *Handler) GetRunMatchingPin(w http.ResponseWriter, r *http.Request) {
	tenantID, principalID, ok := h.rulesCaller(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeRulesErr(w, "GetRunMatchingPin/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	pin, err := h.rules.GetRunMatchingPin(r.Context(), tenantID, runID)
	if err != nil {
		h.writeRulesErr(w, "GetRunMatchingPin", err)
		return
	}
	writeJSON(w, http.StatusOK, pin)
}

// WithEngineIdentity sets the matching engine service identity, which is
// refused at the certification endpoint however it was authenticated.
func (h *Handler) WithEngineIdentity(id string) *Handler {
	h.engineIdentity = strings.TrimSpace(id)
	return h
}
