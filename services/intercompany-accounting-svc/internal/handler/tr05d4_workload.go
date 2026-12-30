package handler

import (
	"context"
	"net/http"
	"strings"

	"zoiko.io/intercompany-accounting-svc/internal/workload"
)

// What a workload may do here (tracker TR-05d4b; CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B18).
//
// A request reaches these rules only through the workload port (internal/workload: mutual TLS, the workload's own
// certificate-bound envelope for a tenant, a route registered for it), so workload.FromContext is never set on the
// plaintext listener. On top of that, every workload request is checked here as Q12 asks:
//
//   - entity: the workload action INTERCOMPANY_TREASURY_RETURN_CORRECT on the entity (the pair's source entity to open,
//     the leg's entity to record a leg), in the envelope's tenant;
//   - what: a correction under the workload's own namespace only (treasury-svc: correction_ref
//     "treasury-return:<return_id>"), and a leg only of such a correction;
//   - journals: a leg's correction journal is verified in general-ledger-svc as before (a linked correction of the
//     leg's original journal, moving the intercompany position back by exactly the leg's principal), and
//     general-ledger-svc lets treasury post corrections only of journals an accounting event posted;
//   - evidence: reason and evidence_ref are required as for anyone (TR-05d2);
//   - actor: the person accountable is named and recorded apart from the workload principal.

// actionTreasuryReturnCorrect is the workload action (access-control 000082).
const actionTreasuryReturnCorrect = "INTERCOMPANY_TREASURY_RETURN_CORRECT"

// maxAccountableActorLength is the width of the accountable_actor_id columns (migration 000013).
const maxAccountableActorLength = 255

// workloadRefPrefixes is the correction_ref namespace each workload corrects under.
var workloadRefPrefixes = map[string]string{"treasury-svc": "treasury-return:"}

// WorkloadRoutes are the routes the workload port admits, per workload.
func WorkloadRoutes() map[string][]workload.Route {
	return map[string][]workload.Route{"treasury-svc": {
		workload.R(http.MethodPost, `/v1/intercompany/entries/[^/]+/corrections`),
		workload.R(http.MethodPost, `/v1/intercompany/corrections/[^/]+/legs`),
		workload.R(http.MethodPost, `/v1/intercompany/entries`), // tracker TR-05b1: the transfer's own pair
	}}
}

// callerWorkload is the workload a request came from, "" for a person.
func callerWorkload(ctx context.Context) string {
	c, _ := workload.FromContext(ctx)
	return c.Workload
}

// accountableActor is who is accountable for a correction or leg: the person the request names, or the person
// writing it (authorizeCorrection has already refused a person naming anyone else, and a workload naming nobody).
func accountableActor(principalID, named string) string {
	if named != "" {
		return named
	}
	return principalID
}

func validAccountableActor(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && len(s) <= maxAccountableActorLength
}

// authorizeCorrection authorizes opening a correction, or recording one of its legs, on entity: a person as before
// (INTERCOMPANY_ENTRY_CORRECT), a workload by the rules above. ref is the correction's correction_ref, named is the
// request's accountable_actor_id. It writes the refusal and returns false.
func (h *Handler) authorizeCorrection(w http.ResponseWriter, r *http.Request, principalID, entity, ref, named string) bool {
	ctx := r.Context()
	caller, isWorkload := workload.FromContext(ctx)
	if !isWorkload {
		if named != "" && named != principalID {
			writeError(w, http.StatusBadRequest, "invalid_accountable_actor",
				"a person correcting a pair is its accountable actor; accountable_actor_id is for a workload's corrections")
			return false
		}
		if err := h.authz.CheckAllowed(ctx, principalID, entity, actionCorrectEntry); err != nil {
			h.writeAuthzErr(w, err)
			return false
		}
		return true
	}
	prefix := workloadRefPrefixes[caller.Workload]
	switch {
	case prefix == "" || !strings.HasPrefix(ref, prefix) || len(ref) == len(prefix):
		writeError(w, http.StatusForbidden, "workload_source", "this workload corrects only under its own correction refs ("+prefix+"...)")
		return false
	case !validAccountableActor(named) || named == principalID:
		writeError(w, http.StatusBadRequest, "invalid_accountable_actor",
			"a workload's correction names the person accountable for it (accountable_actor_id, at most 255 characters), who is not the workload")
		return false
	}
	if err := h.authz.CheckAllowed(ctx, principalID, entity, actionTreasuryReturnCorrect); err != nil {
		h.writeAuthzErr(w, err)
		return false
	}
	return true
}
