package handler

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// MatterStateHandler serves the ON_HOLD and ARCHIVED states and the explicit access list of LEG-09. It reuses the
// matter handler's visibility rule and authorization, so a restricted matter stays a 404 to anyone off its list.
type MatterStateHandler struct {
	*MatterHandler
	st store.MatterStateStore
}

func NewMatterStateHandler(base *MatterHandler, st store.MatterStateStore) *MatterStateHandler {
	return &MatterStateHandler{MatterHandler: base, st: st}
}

func RegisterMatterStateRoutes(r chi.Router, h *MatterStateHandler) {
	r.Post("/v1/legal-matters/{id}/accept-intake", withExpectedVersion(h.reasonRoute(actionMatterOpen, "failed to accept matter intake", store.MatterStateStore.AcceptIntake)))
	r.Post("/v1/legal-matters/{id}/decline-intake", withExpectedVersion(h.reasonRoute(actionMatterClose, "failed to decline matter intake", store.MatterStateStore.DeclineIntake)))
	r.Post("/v1/legal-matters/{id}/pause", withExpectedVersion(h.reasonRoute(actionMatterUpdate, "failed to pause matter", store.MatterStateStore.PauseMatter)))
	r.Post("/v1/legal-matters/{id}/resume", withExpectedVersion(h.reasonRoute(actionMatterUpdate, "failed to resume matter", store.MatterStateStore.ResumeMatter)))
	r.Post("/v1/legal-matters/{id}/archive", withExpectedVersion(h.reasonRoute(actionMatterClose, "failed to archive matter", store.MatterStateStore.ArchiveMatter, h.archiveGate)))
	r.Get("/v1/legal-matters/{id}/archive-readiness", h.ArchiveReadiness)
	r.Post("/v1/legal-matters/{id}/unarchive", withExpectedVersion(h.reasonRoute(actionMatterReopen, "failed to unarchive matter", store.MatterStateStore.UnarchiveMatter)))
	r.Post("/v1/legal-matters/{id}/access", h.GrantAccess)
	r.Get("/v1/legal-matters/{id}/access", h.ListAccess)
	r.Post("/v1/legal-matters/{id}/access/{access_id}/revoke", h.RevokeAccess)
}

func (h *MatterStateHandler) reasonRoute(action, what string,
	op func(store.MatterStateStore, context.Context, string, domain.ReasonRequest, store.Audit) (*domain.Matter, error),
	gates ...func(http.ResponseWriter, *http.Request, *domain.Matter, string) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req domain.ReasonRequest
		if !decode(w, r, &req) {
			return
		}
		if err := req.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		mt, who, ok := h.guard(w, r, action, false)
		if !ok {
			return
		}
		for _, gate := range gates {
			if !gate(w, r, mt, who) {
				return
			}
		}
		got, err := op(h.st, r.Context(), mt.MatterID, req, auditOf(r, who))
		if err != nil {
			h.writeMatterErr(w, what, err)
			return
		}
		writeJSON(w, http.StatusOK, got)
	}
}

// GrantAccess adds a principal to a matter's access list. It needs the classify action, because it changes who may
// see the matter, and the caller must themselves be able to change the matter.
func (h *MatterStateHandler) GrantAccess(w http.ResponseWriter, r *http.Request) {
	var req domain.GrantAccessRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(h.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.guard(w, r, actionMatterClassify, false)
	if !ok {
		return
	}
	g, err := h.st.GrantMatterAccess(r.Context(), mt.MatterID, req, h.today(), auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to grant access", err)
		return
	}
	writeJSON(w, http.StatusCreated, g)
}

func (h *MatterStateHandler) RevokeAccess(w http.ResponseWriter, r *http.Request) {
	var req domain.ReasonRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.guard(w, r, actionMatterClassify, false)
	if !ok {
		return
	}
	g, err := h.st.RevokeMatterAccess(r.Context(), mt.MatterID, chi.URLParam(r, "access_id"), req, h.today(), auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to revoke access", err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

// ListAccess shows who may see the matter. Only someone already on the list may read it.
func (h *MatterStateHandler) ListAccess(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := h.guard(w, r, actionMatterRead, true)
	if !ok {
		return
	}
	list, err := h.ms.ListMatterAccess(r.Context(), mt.MatterID, h.today())
	if err != nil {
		h.writeMatterErr(w, "failed to list access", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"access": list, "count": len(list)})
}

// archiveGate is the T50 gate on archiving: releasing a closed matter's archive needs a sealed EXPORT evidence
// manifest (source digests and an unexpired access expiry) in evidence-manifest-svc. It is advisory unless
// MATTER_REQUIRE_EVIDENCE_MANIFEST is on. A matter that is not CLOSED is left to the store's own status refusal.
func (h *MatterStateHandler) archiveGate(w http.ResponseWriter, r *http.Request, mt *domain.Matter, who string) bool {
	if mt.Status != domain.MatterClosed {
		return true
	}
	ready := h.matterArchiveReadiness(r.Context(), mt, who, r.Header.Get("X-Correlation-ID"))
	if ready.Ready {
		return true
	}
	status, code, msg := http.StatusUnprocessableEntity, "evidence_manifest_blocked", "matter archive cannot be released: no sealed evidence manifest covers the export"
	if ready.Unavailable() {
		status, code, msg = http.StatusServiceUnavailable, "evidence_manifest_unavailable", "the evidence manifest gate could not be evaluated, so the archive was not released"
	}
	writeJSON(w, status, map[string]interface{}{"error": msg, "code": code, "readiness": ready})
	return false
}

// ArchiveReadiness reports the archive gate for a matter without changing anything.
func (h *MatterStateHandler) ArchiveReadiness(w http.ResponseWriter, r *http.Request) {
	mt, who, ok := h.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, h.matterArchiveReadiness(r.Context(), mt, who, r.Header.Get("X-Correlation-ID")))
}
