package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/workload"
)

// What a workload may do here (tracker TR-05d4b; CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B35).
//
// A request reaches these rules only through the workload port (internal/workload: mutual TLS, the workload's own
// certificate-bound envelope for a tenant, a route registered for it), so workload.FromContext is never set on the
// plaintext listener. On top of that, every workload request is checked here as Q12 asks, independently of the caller:
//
//   - entity: the workload action GL_TREASURY_RETURN_CORRECT on the entity, in the envelope's tenant
//     (authorization-svc: the tenant's workload binding narrows, a grant on the entity allows);
//   - what: a linked correction only, never an ordinary event, never a soft-close override (a closed period goes to
//     the Controller, Q11);
//   - source event: in the workload's own namespace (treasury-svc: "treasury-return:<return_id>");
//   - journals: only journals an accounting event posted are readable or correctable; a manual journal is not the
//     workload's ("reject ... manual journal access");
//   - evidence: the correction's evidence_ref and reason are required as for anyone (TR-05d1);
//   - actor: the person accountable for the correction is named and recorded apart from the workload principal.

// actionTreasuryReturnCorrect is the workload action (access-control 000081).
const actionTreasuryReturnCorrect = "GL_TREASURY_RETURN_CORRECT"

// maxAccountableActorLength is the width of journal_corrections.accountable_actor_id.
const maxAccountableActorLength = 255

// workloadSourcePrefixes is the source-event namespace each workload posts under.
var workloadSourcePrefixes = map[string]string{"treasury-svc": "treasury-return:"}

// WorkloadRoutes are the routes the workload port admits, per workload.
func WorkloadRoutes() map[string][]workload.Route {
	return map[string][]workload.Route{"treasury-svc": {
		workload.R(http.MethodGet, `/v1/journals/[^/]+`),
		workload.R(http.MethodGet, `/v1/postings/by-source`),
		workload.R(http.MethodPost, `/v1/postings/events`),
	}}
}

// callerWorkload is the workload a request came from, "" for a person.
func callerWorkload(ctx context.Context) string {
	c, _ := workload.FromContext(ctx)
	return c.Workload
}

// accountableActor is who is accountable for a correction: the person the request names, or the person posting it.
// A person's own request names nobody else (authorizeEventPosting); a workload's always names someone. The reprocess
// of a workload's failed correction replays the captured request, so the person it named stays accountable and the
// person reprocessing it is the creator.
func accountableActor(principalID string, c *domain.PostingCorrection) string {
	if c != nil && c.AccountableActorID != "" {
		return c.AccountableActorID
	}
	return principalID
}

// postingViewAction is the action a posting execution is read under.
func postingViewAction(ctx context.Context) string {
	if _, ok := workload.FromContext(ctx); ok {
		return actionTreasuryReturnCorrect
	}
	return actionPostingView
}

func validAccountableActor(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && len(s) <= maxAccountableActorLength
}

// authorizeEventPosting authorizes POST /v1/postings/events: a person as before (GL_POSTING_EXECUTE), a workload by
// the rules above. It writes the refusal and returns false.
func (h *Handler) authorizeEventPosting(w http.ResponseWriter, r *http.Request, tenantID, principalID string, req domain.PostAccountingEventRequest) bool {
	ctx := r.Context()
	caller, isWorkload := workload.FromContext(ctx)
	if !isWorkload {
		if c := req.Correction; c != nil && c.AccountableActorID != "" && c.AccountableActorID != principalID {
			writeError(w, http.StatusBadRequest, "invalid_accountable_actor",
				"a person posting a correction is its accountable actor; accountable_actor_id is for a workload's corrections")
			return false
		}
		if err := h.authz.CheckAllowed(ctx, principalID, req.LegalEntityID, actionPostingExecute); err != nil {
			h.writeAuthzErr(w, err)
			return false
		}
		return true
	}
	prefix := workloadSourcePrefixes[caller.Workload]
	switch {
	case req.Correction == nil:
		writeError(w, http.StatusForbidden, "workload_scope", "this workload posts linked corrections only")
		return false
	case prefix == "" || !strings.HasPrefix(req.SourceEventID, prefix) || len(req.SourceEventID) == len(prefix):
		writeError(w, http.StatusForbidden, "workload_source", "this workload posts only under its own source events ("+prefix+"...)")
		return false
	case req.OverrideSoftClose:
		writeError(w, http.StatusForbidden, "workload_scope", "a workload never overrides a soft close; a closed period is the Controller's decision")
		return false
	case !validAccountableActor(req.Correction.AccountableActorID) || req.Correction.AccountableActorID == principalID:
		writeError(w, http.StatusBadRequest, "invalid_accountable_actor",
			"a workload's correction names the person accountable for it (accountable_actor_id, at most 255 characters), who is not the workload")
		return false
	}
	if err := h.authz.CheckAllowed(ctx, principalID, req.LegalEntityID, actionTreasuryReturnCorrect); err != nil {
		h.writeAuthzErr(w, err)
		return false
	}
	header, _, err := h.store.GetJournal(ctx, req.Correction.CorrectsJournalID)
	if err != nil {
		h.log.Error("workload correction: the original journal could not be read", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return false
	}
	if header == nil || header.TenantID != tenantID {
		return true // the correction's own checks answer journal_not_found
	}
	return h.requireEventPosted(w, r, tenantID, header)
}

// requireEventPosted refuses a journal no accounting event posted: its source event's execution must be an EVENT
// execution that wrote this very journal (a manual journal may carry a source_event_id, but never such an execution).
func (h *Handler) requireEventPosted(w http.ResponseWriter, r *http.Request, tenantID string, header *domain.JournalHeader) bool {
	if header.SourceEventID != nil && *header.SourceEventID != "" {
		exec, err := h.store.GetPostingExecutionBySource(r.Context(), tenantID, *header.SourceEventID)
		switch {
		case err == nil:
			if exec.Kind == domain.PostingExecutionKindEvent && exec.JournalID != nil && *exec.JournalID == header.JournalID {
				return true
			}
		case !errors.Is(err, domain.ErrPostingExecutionNotFound):
			h.log.Error("workload: the journal's posting execution could not be read", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
			return false
		}
	}
	writeError(w, http.StatusForbidden, "workload_scope", "a workload reads and corrects only journals an accounting event posted")
	return false
}

// workloadMayRead applies the workload rules to GET /v1/journals/{id}; a person's read is unchanged.
func (h *Handler) workloadMayRead(w http.ResponseWriter, r *http.Request, header *domain.JournalHeader) bool {
	caller, ok := workload.FromContext(r.Context())
	if !ok {
		return true
	}
	if header.TenantID != caller.TenantID { // the store reads in the request's tenant; this is the second wall
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return false
	}
	if err := h.authz.CheckAllowed(r.Context(), caller.PrincipalID, header.LegalEntityID, actionTreasuryReturnCorrect); err != nil {
		h.writeAuthzErr(w, err)
		return false
	}
	return h.requireEventPosted(w, r, caller.TenantID, header)
}

// workloadMayReadExecution applies the workload rules to GET /v1/postings/by-source: an event's execution only.
func workloadMayReadExecution(w http.ResponseWriter, r *http.Request, exec *domain.PostingExecution) bool {
	if _, ok := workload.FromContext(r.Context()); !ok || exec.Kind == domain.PostingExecutionKindEvent {
		return true
	}
	writeError(w, http.StatusForbidden, "workload_scope", "a workload reads only the executions of accounting events")
	return false
}
