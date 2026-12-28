package handler

// E5 (directive ZS-LEG-DEC-083, PROPOSED): split of broad actions. The single route-to-action table lives here.
// With LEGAL_SPLIT_ACTIONS_ENFORCED unset/false the legacy action is enforced exactly as before; with true the distinct
// action is enforced INSTEAD (never either, never both). Both actions are registered deny-by-default by access-control-svc
// migration 000098; no role holds the new ones until IAM maps them.

const (
	routeDeadlineOverride = "POST /v1/obligation-disputes/{dispute_id}/deadline-override"
	routeReconcile        = "POST /v1/obligation-disputes/{dispute_id}/reconcile"
	// Q8: the decision on a queued withdrawal review uses an action distinct from the request to withdraw (maker-checker stays).
	routeWithdrawalReviewApprove = "POST /v1/obligation-disputes/{dispute_id}/withdrawal-reviews/{review_id}/approve"
	routeWithdrawalReviewDecline = "POST /v1/obligation-disputes/{dispute_id}/withdrawal-reviews/{review_id}/decline"

	actionDisputeDeadlineOverrideSplit = "OBLIGATION_DISPUTE_DEADLINE_OVERRIDE"
	actionDisputeReconcileSplit        = "OBLIGATION_DISPUTE_RECONCILE"
	// PROPOSED, not IAM-reviewed: registered deny-by-default by access-control-svc migration 000099, granted to nothing.
	actionDisputeWithdrawalReviewDecideSplit = "OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE"
)

type splitAction struct{ Legacy, Split string }

// splitActionTable is the one place the legacy and split actions of the migrated routes are named.
var splitActionTable = map[string]splitAction{
	routeDeadlineOverride: {Legacy: actionDisputeResolve, Split: actionDisputeDeadlineOverrideSplit},
	routeReconcile:        {Legacy: actionDisputeReview, Split: actionDisputeReconcileSplit},
	routeWithdrawalReviewApprove: {Legacy: actionDisputeWithdraw, Split: actionDisputeWithdrawalReviewDecideSplit},
	routeWithdrawalReviewDecline: {Legacy: actionDisputeWithdraw, Split: actionDisputeWithdrawalReviewDecideSplit},
}

// WithSplitActions sets LEGAL_SPLIT_ACTIONS_ENFORCED.
func (h *Handler) WithSplitActions(on bool) *Handler { h.splitActions = on; return h }

// splitAction returns the single action enforced for a migrated route.
func (h *Handler) splitAction(route string) string {
	e, ok := splitActionTable[route]
	if !ok {
		panic("handler: route has no split-action entry: " + route)
	}
	if h.splitActions {
		return e.Split
	}
	return e.Legacy
}
