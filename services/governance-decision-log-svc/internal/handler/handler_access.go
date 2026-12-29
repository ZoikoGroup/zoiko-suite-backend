package handler

import (
	"errors"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"zoiko.io/governance-decision-log-svc/internal/authz"
)

// GetAccess handles GET /v1/access?legal_entity_id= (16 Dec 2026, Governance
// Log walkthrough step 11): what the caller may do on this ledger — read,
// replay, seal — so the console can hide what a person cannot open instead of
// trying it and failing.
//
// Asking "may I" refuses nothing, so every check is a probe:
// authorization-svc keeps each one in access_decision_log and relays no DENY
// to this ledger (the same flag as the F1 entity probe). A refusal is still
// recorded the moment the person actually tries a read.
//
// Each answer follows the rule of the route it stands for: read counts the
// given entity, then the platform scope (authorizeReadOf); replay counts only
// the decision's own entity — the given one, or the platform scope when none
// is given — because ReplayDecision has no platform fallback; seal is
// tenant-wide (platform scope only), as SealPackage checks it. An
// unreachable authorization-svc is 503: a guessed answer would show or hide
// the wrong things.
func (h *Handler) GetAccess(w http.ResponseWriter, r *http.Request) {
	_, principalID, ok := h.tenantAndReader(w, r)
	if !ok {
		return
	}
	entity := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	scopes := []string{h.authzPlatformScopeID}
	if entity != "" && entity != h.authzPlatformScopeID {
		scopes = []string{entity, h.authzPlatformScopeID}
	}
	may := func(action string, in []string) (bool, error) {
		for _, scope := range in {
			err := h.authz.ProbeAllowed(r.Context(), principalID, scope, action)
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, authz.ErrDenied) {
				return false, err
			}
		}
		return false, nil
	}
	read, err := may(ActionReadDecision, scopes)
	var replay, seal bool
	if err == nil {
		replay, err = may(ActionReplayDecision, scopes[:1])
	}
	if err == nil {
		seal, err = may(ActionSealEvidence, []string{h.authzPlatformScopeID})
	}
	if err != nil {
		h.log.Error("GetAccess: authorization check failed", zap.String("principal_id", principalID), zap.Error(err))
		problem(w, r, http.StatusServiceUnavailable, "AUTHZ_UNAVAILABLE", "Authorization Service Unavailable", "Authorization service unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"principal_id": principalID,
		"read":         read,
		"replay":       replay,
		"seal":         seal,
	})
}
