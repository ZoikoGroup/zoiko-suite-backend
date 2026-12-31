package handler

// Directive ZS-LEG-DEC-083 item E5 (PROPOSED, unsigned ratification): split the broad actions. Access-control migration
// 000098 registered the distinct actions below (deny by default, no grants). LEGAL_SPLIT_ACTIONS_ENFORCED chooses, for
// the whole process, which ONE action each route asks about:
//
//	false (default, unset or blank)  the legacy action, exactly as before this change.
//	true                             the distinct action INSTEAD of the legacy one.
//
// It is never an OR: a caller holding only the other action is refused (403), and the route never asks for both. Switching
// the flag to true before IAM has mapped roles to the new actions and the legacy grants have been audited locks those
// callers out, which is the intended default-deny outcome.

type splitRoute string

const (
	routeSupersessionApprove splitRoute = "evidence supersession approve"
	routeShareFilingReview   splitRoute = "share filing acknowledgement review"
	routeShareFilingResolve  splitRoute = "share filing resolve"
)

const (
	actionRegisterEvidenceSupersedeApprove = "REGISTER_EVIDENCE_SUPERSEDE_APPROVE"
	actionShareFilingReview                = "SHARE_FILING_REVIEW"
	actionShareFilingResolve               = "SHARE_FILING_RESOLVE"
)

// splitActionTable is the one place the routes and their legacy and distinct actions are listed.
// Not split: evidence supersession PROPOSE (still REGISTER_EVIDENCE_RECORD, no distinct action registered), the
// acknowledge routes (still SHARE_FILING_ACKNOWLEDGE), REGISTER_EVIDENCE_RESTRICT (already distinct) and the signed callback.
var splitActionTable = map[splitRoute]struct{ Legacy, Split string }{
	routeSupersessionApprove: {actionRegisterEvidenceRecord, actionRegisterEvidenceSupersedeApprove},
	routeShareFilingReview:   {actionShareFilingAcknowledge, actionShareFilingReview},
	routeShareFilingResolve:  {actionShareFilingAcknowledge, actionShareFilingResolve},
}

// WithSplitActions sets LEGAL_SPLIT_ACTIONS_ENFORCED.
func (h *RegisterEvidenceHandler) WithSplitActions(enforced bool) *RegisterEvidenceHandler {
	h.splitActions = enforced
	return h
}

// splitAction returns the single action the route enforces under the current setting.
func (h *RegisterEvidenceHandler) splitAction(route splitRoute) string {
	e := splitActionTable[route]
	if h.splitActions {
		return e.Split
	}
	return e.Legacy
}
