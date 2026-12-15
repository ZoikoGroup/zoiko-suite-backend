package handler

import (
	"context"
	"net/http"

	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/eligibility"
)

// EligibilityChecker answers the mandatory "identity and eligibility"
// onboarding prerequisite (AT-10, decision D04): how many open work-eligibility
// alerts the worker has. An error means unknown, which refuses the move.
type EligibilityChecker interface {
	OpenEligibilityAlerts(ctx context.Context, c eligibility.Caller, employeeID string) (int, error)
}

// WithEligibility enables the guard. Without it no onboarding prerequisite is
// enforced, so the service entry point always wires it.
func (h *Handler) WithEligibility(e EligibilityChecker) *Handler {
	h.eligibility = e
	return h
}

// checkEligibility runs the guard for a transition. It returns false after
// writing the refusal. Unknown is never treated as met: if the compliance
// service cannot be read the move is refused and nothing is recorded.
func (h *Handler) checkEligibility(w http.ResponseWriter, r *http.Request, a *domain.Action, next domain.State, correlationID string) bool {
	if h.eligibility == nil || !domain.NeedsEligibilityCheck(*a, next) {
		return true
	}
	n, err := h.eligibility.OpenEligibilityAlerts(r.Context(), eligibility.Caller{
		TenantID: a.TenantID, LegalEntityID: a.LegalEntityID, CorrelationID: correlationID,
	}, *a.EmployeeID)
	if err != nil {
		h.log.Warn("onboarding prerequisite could not be checked; transition refused",
			zap.String("action_id", a.ActionID), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "prerequisites_unavailable", domain.ErrPrerequisitesUnavailable.Error())
		return false
	}
	if n > 0 {
		writeError(w, http.StatusUnprocessableEntity, "prerequisites_unmet", domain.ErrPrerequisitesUnmet.Error())
		return false
	}
	return true
}
