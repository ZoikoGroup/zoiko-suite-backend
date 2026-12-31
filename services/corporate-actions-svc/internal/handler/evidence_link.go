package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
)

// CTO directive Q6: supersede or restrict an evidence link. Supersede reuses REGISTER_EVIDENCE_RECORD; restrict requires REGISTER_EVIDENCE_RESTRICT (directive S1) (no other new authorisation
// action is added; see the report for the actions this should eventually have). Neither deletes anything. The
// events they emit carry manifest_rebuild_required for evidence-manifest-svc, which is not called from here.

func pickSupersession(v *domain.EvidenceSupersession) (string, string, interface{}) {
	return v.SupersessionID, v.LegalEntityID, v
}

func pickRestriction(v *domain.EvidenceRestriction) (string, string, interface{}) {
	return v.EvidenceID, v.LegalEntityID, v
}

// visibleEvidence is the last line of defence for normal reads: a restricted link is never returned, whatever the
// store handed back.
func visibleEvidence(in []domain.RegisterEvidence) []domain.RegisterEvidence {
	out := make([]domain.RegisterEvidence, 0, len(in))
	for _, e := range in {
		if e.LinkStatus != domain.LinkRestricted {
			e.ActivelyRelied = e.LinkStatus == domain.LinkActive
			out = append(out, e)
		}
	}
	return out
}

// link reads the link named in the path and authorises the action against its legal entity. A restricted link is
// reported as not found.
func (h *RegisterEvidenceHandler) link(w http.ResponseWriter, r *http.Request, action string) (*domain.RegisterEvidence, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	l, err := h.reg.GetEvidenceLink(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.regErr(w, err, "failed to read the evidence link")
		return nil, "", false
	}
	if l.LinkStatus == domain.LinkRestricted {
		h.regErr(w, domain.ErrEvidenceLinkNotFound, "")
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, l.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, "", false
	}
	return l, principalID, true
}

// proposeSupersession proposes marking a link SUPERSEDED (with its successor) or DISPUTED. The prior reference, its
// file and its digest stay as recorded. Nothing about the link changes until a second person approves.
func (h *RegisterEvidenceHandler) proposeSupersession(w http.ResponseWriter, r *http.Request) {
	var req domain.SupersedeEvidenceLinkRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	l, principalID, ok := h.link(w, r, actionRegisterEvidenceRecord)
	if !ok {
		return
	}
	req.ActingFor = actingFor(r)
	if !checkExpected(w, r, l.LinkVersion) {
		return
	}
	check, reason := domain.CheckNotChecked, ""
	if req.Successor != nil {
		res := h.checks.Document(r.Context(), recordchecks.Caller{TenantID: middleware.GetTenantID(r.Context()),
			PrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID")}, req.Successor.DocumentRef, req.Successor.DigestSHA256)
		switch res.Result {
		case domain.CheckMismatch, domain.CheckNotFound:
			writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{"error": domain.ErrEvidenceDocument.Error(),
				"document_check": res.Result, "detail": res.Detail})
			return
		case domain.CheckVerified:
			check = domain.CheckVerified
		default:
			reason = res.Reason
			if reason == "" {
				reason = domain.ReasonUnavailable
			}
		}
	}
	corr := r.Header.Get("X-Correlation-ID")
	ctx := announceCorr(r.Context(), corr, principalID, "register_evidence.supersession_proposed", pickSupersession)
	out, err := h.reg.ProposeEvidenceSupersession(ctx, l.EvidenceID, principalID, corr, req, check, reason)
	if err != nil {
		h.regErr(w, err, "failed to record the supersession proposal")
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// approveSupersession is the second person's approval: it marks the prior link SUPERSEDED or DISPUTED, attaches the
// successor, and announces that readiness manifests citing the link must be rebuilt as new versions.
func (h *RegisterEvidenceHandler) approveSupersession(w http.ResponseWriter, r *http.Request) {
	l, principalID, ok := h.link(w, r, h.splitAction(routeSupersessionApprove))
	if !ok {
		return
	}
	if !checkExpected(w, r, l.LinkVersion) {
		return
	}
	corr := r.Header.Get("X-Correlation-ID")
	ctx := announceCorr(r.Context(), corr, principalID, "register_evidence.superseded", pickSupersession)
	out, err := h.reg.ApproveEvidenceSupersession(ctx, l.EvidenceID, chi.URLParam(r, "supersession_id"), principalID, actingFor(r), corr)
	if err != nil {
		h.regErr(w, err, "failed to approve the supersession")
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// restrictEvidenceLink marks a link as holding restricted or personal data. It is effective at once and takes the
// link out of every normal read, search and derivative. Nothing is deleted: that is the retention / privacy
// workflow's decision, which acts on the event.
func (h *RegisterEvidenceHandler) restrictEvidenceLink(w http.ResponseWriter, r *http.Request) {
	var req domain.RestrictEvidenceLinkRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	l, principalID, ok := h.link(w, r, actionRegisterEvidenceRestrict)
	if !ok {
		return
	}
	req.ActingFor = actingFor(r)
	if !checkExpected(w, r, l.LinkVersion) {
		return
	}
	corr := r.Header.Get("X-Correlation-ID")
	ctx := announceCorr(r.Context(), corr, principalID, "register_evidence.restricted", pickRestriction)
	out, err := h.reg.RestrictEvidenceLink(ctx, l.EvidenceID, principalID, corr, req)
	if err != nil {
		h.regErr(w, err, "failed to restrict the evidence link")
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// listSupersessions lists the correction proposals against the evidence of one register record, so the second person
// who must approve one can find it. ?status=PROPOSED shows only those still waiting. It needs the record's read action
// and never the action that records evidence: reading a proposal is not acting on it.
func (h *RegisterEvidenceHandler) listSupersessions(subject domain.EvidenceSubject, readAction string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status := r.URL.Query().Get("status")
		if status != "" && status != domain.SupersessionProposed && status != domain.SupersessionApproved {
			writeError(w, http.StatusBadRequest, "status must be PROPOSED or APPROVED")
			return
		}
		ref, _, ok := h.subject(w, r, subject, readAction)
		if !ok {
			return
		}
		list, err := h.reg.ListEvidenceSupersessions(r.Context(), subject, ref.ID, status)
		if err != nil {
			h.regErr(w, err, "failed to list the corrections")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"subject_type": subject, "subject_id": ref.ID, "supersessions": list, "count": len(list)})
	}
}
