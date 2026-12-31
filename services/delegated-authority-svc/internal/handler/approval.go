package handler

// Approval-bound delegation (Doc 03 §9.3 "approval-bound"; DA-4, 30 Dec 2026).
//
// The deployment names, in APPROVAL_BOUND_ACTIONS, the action types whose
// delegation needs a second human beyond the delegator. For those:
//
//  1. POST /v1/delegations creates the grant PROPOSED (workflow_bound), even
//     when the delegator grants their own authority;
//  2. POST /{id}/request-approval opens a single-stage approval in workflow-svc
//     (subject_type delegation_grant, subject_id the grant), as the caller,
//     addressed to a person who is not the maker, the delegator or the
//     delegate and who holds the action in their own right;
//  3. POST /{id}/activate verifies, in workflow-svc, that the approval is
//     APPROVED, is bound to this grant, and was decided by such a person —
//     only then is the grant ACTIVE, recorded as WORKFLOW_APPROVAL with the
//     decider as approver.
//
// The pattern is jurisdiction-rules-svc's J-02 (internal/approval): the
// workflow is read as the caller, so workflow-svc's own read authorization
// and tenant isolation apply, and "cannot tell" fails closed.

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/delegated-authority-svc/internal/domain"
	"zoiko.io/delegated-authority-svc/internal/store"
)

// ApprovalWorkflowType is the workflow_type of the approvals this service opens.
const ApprovalWorkflowType = "DELEGATION_APPROVAL"

// ApprovalSubjectType is the workflow subject_type naming a delegation grant.
const ApprovalSubjectType = "delegation_grant"

// approverRule is the seniority rule, stated once for the policy route and
// the refusals.
const approverRule = "the approver is not the delegation's maker, delegator or delegate, " +
	"and holds the delegated action in their own right on the same legal entity"

// WorkflowClient is workflow-svc, called as the caller (the verified envelope
// is forwarded).
type WorkflowClient interface {
	// OpenApproval opens a single-stage approval of the grant addressed to
	// approverID and returns the workflow id. A refusal by workflow-svc is
	// returned as ErrApprovalNotValid wrapped with its reason; an outage as
	// ErrWorkflowUnavailable.
	OpenApproval(ctx context.Context, d *domain.DelegationGrant, approverID, reason string) (string, error)
	// GetApproval reads the workflow. ErrApprovalNotValid when it does not
	// exist in this tenant or the caller may not read it.
	GetApproval(ctx context.Context, workflowID string) (*domain.WorkflowApproval, error)
}

// WithApprovalBinding configures the approval-bound action types and the
// workflow-svc client. Without it no action type is approval-bound.
func (h *Handler) WithApprovalBinding(actions []string, wf WorkflowClient) *Handler {
	h.boundActions = map[string]bool{}
	for _, a := range actions {
		if a = strings.TrimSpace(a); a != "" {
			h.boundActions[a] = true
		}
	}
	h.workflow = wf
	return h
}

func (h *Handler) isBound(actionType string) bool {
	return h.boundActions[actionType]
}

func (h *Handler) boundList() []string {
	out := make([]string, 0, len(h.boundActions))
	for a := range h.boundActions {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// GetApprovalPolicy answers which action types need a workflow approval.
// GET /v1/delegations/approval-policy
func (h *Handler) GetApprovalPolicy(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, domain.ApprovalPolicy{
		ApprovalBoundActions: h.boundList(),
		ApproverRule:         approverRule,
		WorkflowType:         ApprovalWorkflowType,
		WorkflowAvailable:    h.workflow != nil,
	})
}

// mayManageApproval: the delegator, the maker, or a holder of
// DELEGATION_ADMINISTER on the entity — never the delegate.
func (h *Handler) mayManageApproval(w http.ResponseWriter, r *http.Request, d *domain.DelegationGrant, caller string) bool {
	if caller == d.DelegatePrincipalID {
		h.recordRefusedEscalation(r.Context(), "approval_not_segregated", requestOf(d, d.EffectiveTo), caller, r)
		writeError(w, r, http.StatusForbidden, "approval_not_segregated", "the delegate may not request or record the approval of their own delegation")
		return false
	}
	if caller == d.DelegatorPrincipalID || caller == d.CreatedByPrincipalID {
		return true
	}
	if err := h.checkAllowed(r.Context(), caller, d.LegalEntityID, actionDelegationAdminister); err != nil {
		h.writeAuthzErr(w, r, err)
		return false
	}
	return true
}

// independent reports whether p is none of the grant's three parties.
func independent(d *domain.DelegationGrant, p string) bool {
	return p != "" && p != d.CreatedByPrincipalID && p != d.DelegatorPrincipalID && p != d.DelegatePrincipalID
}

// RequestApproval opens the workflow-svc approval of an approval-bound grant.
// POST /v1/delegations/{id}/request-approval?expected_version=N
// {"approver_principal_id": "...", "reason": "..."}
func (h *Handler) RequestApproval(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	version, ok := expectedVersion(w, r)
	if !ok {
		return
	}
	var req domain.RequestApprovalRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.ApproverPrincipalID = strings.TrimSpace(req.ApproverPrincipalID)
	req.Reason = strings.TrimSpace(req.Reason)
	if req.ApproverPrincipalID == "" || req.Reason == "" {
		writeError(w, r, http.StatusBadRequest, "missing_fields", "approver_principal_id and reason are required")
		return
	}
	caller, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	h.sweepExpired(r.Context())
	d, err := h.store.GetDelegation(r.Context(), chi.URLParam(r, "delegation_id"))
	if err != nil {
		h.writeStoreErr(w, r, err)
		return
	}
	if !h.mayManageApproval(w, r, d, caller) {
		return
	}
	if !d.WorkflowBound {
		writeError(w, r, http.StatusConflict, "not_approval_bound",
			"this delegation is not approval-bound; it is activated by its delegator or an administrator")
		return
	}
	if d.Status != domain.DelegationStatusProposed {
		writeError(w, r, http.StatusConflict, "invalid_transition", "only a PROPOSED delegation awaits approval")
		return
	}
	if !independent(d, req.ApproverPrincipalID) {
		writeError(w, r, http.StatusBadRequest, "approver_not_independent",
			"the approver may not be the delegation's maker, delegator or delegate")
		return
	}
	if h.workflow == nil {
		writeError(w, r, http.StatusServiceUnavailable, "approval_service_unavailable", string(domain.ErrWorkflowUnavailable))
		return
	}
	// One live approval at a time: a pending one is answered, an approved one
	// is waiting to be recorded. A rejected or withdrawn one may be replaced.
	if d.ApprovalWorkflowID != nil && *d.ApprovalWorkflowID != "" {
		cur, err := h.workflow.GetApproval(r.Context(), *d.ApprovalWorkflowID)
		switch {
		case errors.Is(err, domain.ErrWorkflowUnavailable):
			writeError(w, r, http.StatusServiceUnavailable, "approval_service_unavailable", err.Error())
			return
		case err == nil && cur.Status == "APPROVED":
			writeError(w, r, http.StatusConflict, "approval_already_given",
				"the approval was given; activate the delegation to record it")
			return
		case err == nil && !workflowTerminal(cur.Status):
			writeError(w, r, http.StatusConflict, "approval_already_requested",
				"an approval of this delegation is still open in workflow-svc ("+cur.Status+")")
			return
		}
	}
	// Seniority, checked up front so a request cannot be sent to someone who
	// could never satisfy it. Activation checks it again.
	if err := h.authz.CheckHeldInOwnRight(r.Context(), req.ApproverPrincipalID, d.LegalEntityID, d.ActionType); err != nil {
		h.countAuthz("APPROVER_AUTHORITY", err)
		if errors.Is(err, domain.ErrAuthorizationDenied) || errors.Is(err, domain.ErrDelegatorAuthorityDelegated) {
			writeError(w, r, http.StatusUnprocessableEntity, "approver_lacks_authority",
				"the approver does not hold "+d.ActionType+" in their own right on this legal entity")
			return
		}
		writeError(w, r, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
		return
	}
	wid, err := h.workflow.OpenApproval(r.Context(), d, req.ApproverPrincipalID, req.Reason)
	if err != nil {
		if errors.Is(err, domain.ErrApprovalNotValid) {
			writeError(w, r, http.StatusUnprocessableEntity, "workflow_refused", err.Error())
			return
		}
		writeError(w, r, http.StatusServiceUnavailable, "approval_service_unavailable", err.Error())
		return
	}
	h.apply(w, r, d, store.RequestApproval, domain.TransitionInput{ExpectedVersion: version, ActorPrincipalID: caller,
		Reason: req.Reason, WorkflowID: wid, WorkflowApproverID: req.ApproverPrincipalID})
}

// workflowTerminal: a workflow that will never be approved.
func workflowTerminal(status string) bool {
	switch status {
	case "REJECTED", "CANCELLED", "CANCELED", "WITHDRAWN", "EXPIRED", "INVALIDATED", "FAILED":
		return true
	}
	return false
}

// activateBound records the workflow approval of an approval-bound grant.
func (h *Handler) activateBound(w http.ResponseWriter, r *http.Request, d *domain.DelegationGrant, caller string, version int64, reason string) {
	if !h.mayManageApproval(w, r, d, caller) {
		return
	}
	if d.Status != domain.DelegationStatusProposed {
		writeError(w, r, http.StatusConflict, "invalid_transition", "only a PROPOSED delegation can be activated")
		return
	}
	refuse := func(code, msg string) {
		h.recordRefusedEscalation(r.Context(), code, requestOf(d, d.EffectiveTo), caller, r)
		writeError(w, r, http.StatusForbidden, code, msg)
	}
	if d.ApprovalWorkflowID == nil || *d.ApprovalWorkflowID == "" {
		refuse("workflow_approval_required", string(domain.ErrWorkflowApprovalRequired)+"; request one first")
		return
	}
	if h.workflow == nil {
		writeError(w, r, http.StatusServiceUnavailable, "approval_service_unavailable", string(domain.ErrWorkflowUnavailable))
		return
	}
	wf, err := h.workflow.GetApproval(r.Context(), *d.ApprovalWorkflowID)
	if err != nil {
		if errors.Is(err, domain.ErrApprovalNotValid) {
			refuse("approval_not_valid", err.Error())
			return
		}
		writeError(w, r, http.StatusServiceUnavailable, "approval_service_unavailable", err.Error())
		return
	}
	decider, why := h.verifyApproval(r.Context(), d, wf)
	if why != "" {
		if why == "unavailable" {
			writeError(w, r, http.StatusServiceUnavailable, "authz_unavailable", "authorization-svc could not confirm the approver's authority")
			return
		}
		refuse("approval_not_valid", string(domain.ErrApprovalNotValid)+": "+why)
		return
	}
	if !h.keepWithinDelegator(w, r, d, caller, d.EffectiveTo) {
		return
	}
	h.apply(w, r, d, store.Activate, domain.TransitionInput{ExpectedVersion: version, ActorPrincipalID: caller,
		Reason: reason, ApprovalMethod: domain.ApprovalWorkflow, ApprovedByPrincipalID: decider})
}

// verifyApproval returns the workflow's decider, or why the workflow is not
// an approval of d ("unavailable" when authorization-svc could not answer).
func (h *Handler) verifyApproval(ctx context.Context, d *domain.DelegationGrant, wf *domain.WorkflowApproval) (string, string) {
	switch {
	case wf.Status != "APPROVED":
		return "", "the approval is " + nonEmpty(wf.Status, "not decided") + ", not APPROVED"
	case wf.SubjectType != ApprovalSubjectType || wf.SubjectID != d.DelegationID:
		return "", "the approval is not bound to this delegation"
	case len(wf.Deciders) == 0:
		return "", "the approval records no decision"
	}
	for _, p := range wf.Deciders {
		if !independent(d, p) {
			return "", "the approval was decided by the delegation's maker, delegator or delegate"
		}
	}
	decider := wf.Deciders[len(wf.Deciders)-1]
	if err := h.authz.CheckHeldInOwnRight(ctx, decider, d.LegalEntityID, d.ActionType); err != nil {
		h.countAuthz("APPROVER_AUTHORITY", err)
		if errors.Is(err, domain.ErrAuthorizationDenied) || errors.Is(err, domain.ErrDelegatorAuthorityDelegated) {
			return "", "the approver does not hold " + d.ActionType + " in their own right"
		}
		return "", "unavailable"
	}
	return decider, ""
}
