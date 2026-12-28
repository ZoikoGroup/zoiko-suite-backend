package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/domain"
)

// registerLifecycleRoutes mounts the round-2 (Q1) permit lifecycle routes under /v1/permits.
func registerLifecycleRoutes(r chi.Router, p *PermitHandler) {
	r.Post("/{id}/reject", withExpectedVersion(p.RejectApplication))
	r.Post("/{id}/change-requests", withExpectedVersion(p.RequestChange))
	r.Get("/{id}/change-requests", p.ListChanges)
	r.Post("/{id}/change-requests/{request_id}/approve", withExpectedVersion(p.ApproveChange))
	r.Post("/{id}/change-requests/{request_id}/decline", withExpectedVersion(p.DeclineChange))
	r.Post("/{id}/authority-facts", withExpectedVersion(p.RecordFact))
	r.Get("/{id}/authority-facts", p.ListFacts)
	r.Get("/{id}/conflicts", p.ListConflicts)
	r.Post("/{id}/conflicts/{conflict_id}/resolve", withExpectedVersion(p.ResolveConflict))
	r.Post("/{id}/evidence/{evidence_id}/verify", p.VerifyEvidence)
	r.Get("/{id}/renewals", p.ListRenewals)
	r.Post("/{id}/authority-references", p.AddAuthorityReference)
	r.Get("/{id}/authority-references", p.ListAuthorityReferences)
	r.Post("/{id}/filing-links", withExpectedVersion(p.LinkFiling))
	r.Post("/{id}/filing-links/{filing_id}/unlink", withExpectedVersion(p.UnlinkFiling))
	r.Get("/{id}/filing-links", p.ListFilingLinks)
}

// lifecycleReady answers 501 when the store has no round-2 support.
func (p *PermitHandler) lifecycleReady(w http.ResponseWriter) bool {
	if p.lifecycle == nil {
		writeError(w, http.StatusNotImplemented, "permit lifecycle control is not available")
		return false
	}
	return true
}

// RejectApplication records the authority's refusal of an application, against its evidence. Final.
func (p *PermitHandler) RejectApplication(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.RejectApplicationRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitStatusChange)
	if !ok {
		return
	}
	got, err := p.lifecycle.RejectPermitApplication(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to record the rejection", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// changeAction is the action that authorises raising a request of each kind.
func changeAction(kind string) string {
	switch kind {
	case domain.ChangeRevoke:
		return ActionPermitTerminate
	case domain.ChangeSuspend, domain.ChangeReinstate:
		return ActionPermitStatusChange
	default:
		return ActionPermitUpdate
	}
}

// RequestChange raises a maker-checker request (suspend, revoke, reinstate, variation, authoritative correction).
func (p *PermitHandler) RequestChange(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.ChangeRequestInput
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, changeAction(req.Kind))
	if !ok {
		return
	}
	got, err := p.lifecycle.RequestPermitChange(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to raise the change request", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

func (p *PermitHandler) ListChanges(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.lifecycle.ListPermitChangeRequests(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to list change requests", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"change_requests": list, "count": len(list)})
}

// ApproveChange is the checker's step: PERMIT_CHANGE_APPROVE, and the approver must not be the requester.
func (p *PermitHandler) ApproveChange(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.ChangeDecision
	if !decodePermit(w, r, &req) {
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitChangeApprove)
	if !ok {
		return
	}
	// H6: approval that certifies a recorded authority act or changes legally relied-on state is stopped by containment; the
	// entity's own protective (ENTITY_INITIATED) suspension and revocation approvals are never stopped (Yash decision Q1,
	// 28 Dec 2026, not yet ratified by seniors). The request's kind is read from the register,
	// after authorization and before the approval, so a contained approval changes nothing.
	pending, err := p.lifecycle.ListPermitChangeRequests(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to approve the change request", err)
		return
	}
	for _, c := range pending {
		if c.RequestID == chi.URLParam(r, "request_id") && domain.ChangeApprovalGated(c.Kind, c.AuthorityAction) {
			if p.contained(w, r, pm.LegalEntityID, containment.ClassPermitChangeApproval) {
				return
			}
			break
		}
	}
	cr, got, err := p.lifecycle.ApprovePermitChange(r.Context(), pm.PermitID, chi.URLParam(r, "request_id"), req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to approve the change request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"change_request": cr, "permit": got})
}

func (p *PermitHandler) DeclineChange(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.ChangeDecision
	if !decodePermit(w, r, &req) {
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitChangeApprove)
	if !ok {
		return
	}
	cr, err := p.lifecycle.DeclinePermitChange(r.Context(), pm.PermitID, chi.URLParam(r, "request_id"), req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to decline the change request", err)
		return
	}
	writeJSON(w, http.StatusOK, cr)
}

// RecordFact records what a regulator source states. A disagreeing fact opens an AUTHORITY_CONFLICT routed to Legal.
func (p *PermitHandler) RecordFact(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.AuthorityFactRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	fact, conflict, err := p.lifecycle.RecordAuthorityFact(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to record the authority fact", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{"fact": fact, "conflict": conflict, "conflict_opened": conflict != nil})
}

func (p *PermitHandler) ListFacts(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.lifecycle.ListAuthorityFacts(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to list authority facts", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"facts": list, "count": len(list)})
}

func (p *PermitHandler) ListConflicts(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.lifecycle.ListPermitConflicts(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to list conflicts", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"conflicts": list, "count": len(list)})
}

// ResolveConflict is Legal's resolution: PERMIT_CONFLICT_RESOLVE, independent of whoever raised or recorded the facts.
func (p *PermitHandler) ResolveConflict(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.ResolveConflictRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitConflictResolve)
	if !ok {
		return
	}
	// Certification-type command: stopped by a PERMIT_CONFLICT_RESOLUTION containment switch or a tenant-wide switch. Runs after authorization, before the store call.
	if p.contained(w, r, pm.LegalEntityID, containment.ClassPermitConflictResolution) {
		return
	}
	got, err := p.lifecycle.ResolvePermitConflict(r.Context(), pm.PermitID, chi.URLParam(r, "conflict_id"), req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to resolve the conflict", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// VerifyEvidence records an independent reviewer's decision on one evidence item: PERMIT_EVIDENCE_VERIFY.
func (p *PermitHandler) VerifyEvidence(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.VerifyEvidenceRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitEvidenceVerify)
	if !ok {
		return
	}
	// Certification-type command: stopped by a PERMIT_EVIDENCE_VERIFICATION containment switch or a tenant-wide switch. Runs after authorization, before the store call.
	if p.contained(w, r, pm.LegalEntityID, containment.ClassPermitEvidenceVerification) {
		return
	}
	got, err := p.lifecycle.VerifyPermitEvidence(r.Context(), pm.PermitID, chi.URLParam(r, "evidence_id"), req, eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to record the verification", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

func (p *PermitHandler) ListRenewals(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.lifecycle.ListPermitRenewals(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to list renewals", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"renewals": list, "count": len(list)})
}

// AddAuthorityReference records a reference an authority issued (L14): PERMIT_UPDATE. It never changes the permit, is not
// proof of grant and is always UNVERIFIED.
func (p *PermitHandler) AddAuthorityReference(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.AuthorityReferenceRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	got, err := p.lifecycle.AddAuthorityReference(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to record the authority reference", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

func (p *PermitHandler) ListAuthorityReferences(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.lifecycle.ListAuthorityReferences(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to list authority references", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"authority_references": list, "count": len(list), "verification_status": domain.VerificationUnverified, "authority_adapter": domain.AuthorityAdapterNotConnected})
}

// LinkFiling links the permit to a filing of the same legal entity.
func (p *PermitHandler) LinkFiling(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.FilingLinkRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	got, err := p.lifecycle.LinkPermitFiling(r.Context(), pm.PermitID, req, eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to link the filing", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

func (p *PermitHandler) UnlinkFiling(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	var req domain.UnlinkRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	got, err := p.lifecycle.UnlinkPermitFiling(r.Context(), pm.PermitID, chi.URLParam(r, "filing_id"), req, eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to unlink the filing", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (p *PermitHandler) ListFilingLinks(w http.ResponseWriter, r *http.Request) {
	if !p.lifecycleReady(w) {
		return
	}
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.lifecycle.ListPermitFilingLinks(r.Context(), pm.PermitID, r.URL.Query().Get("history") == "true")
	if err != nil {
		p.writePermitErr(w, "failed to list filing links", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"links": list, "count": len(list)})
}
