package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// MatterWorkHandler serves the parties, workstreams and spend links of LEG-09. It reuses the matter handler's
// visibility rule and authorization.
//
// Parties and spend links follow the matter's ordinary rule. Workstreams carry legal strategy, so like evidence
// they are read and written only by principals on the access list, whatever the privilege class (spec 11.1), and
// writing them needs more than a VIEW grant.
type MatterWorkHandler struct {
	*MatterHandler
	ws store.MatterWorkStore
}

func NewMatterWorkHandler(base *MatterHandler, ws store.MatterWorkStore) *MatterWorkHandler {
	return &MatterWorkHandler{MatterHandler: base, ws: ws}
}

func RegisterMatterWorkRoutes(r chi.Router, h *MatterWorkHandler) {
	r.Post("/v1/legal-matters/{id}/parties", h.AddParty)
	r.Get("/v1/legal-matters/{id}/parties", h.ListMatterParties)
	r.Post("/v1/legal-matters/{id}/parties/{party_id}/end", h.EndParty)
	r.Post("/v1/legal-matters/{id}/workstreams", h.AddWorkstream)
	r.Get("/v1/legal-matters/{id}/workstreams", h.ListWorkstreams)
	r.Post("/v1/legal-matters/{id}/workstreams/{workstream_id}/status", h.ChangeWorkstreamStatus)
	r.Post("/v1/legal-matters/{id}/workstreams/{workstream_id}/notes", h.AddWorkstreamNote)
	r.Post("/v1/legal-matters/{id}/spend-links", h.AddSpendLink)
	r.Get("/v1/legal-matters/{id}/spend-links", h.ListSpendLinks)
	r.Post("/v1/legal-matters/{id}/spend-links/{link_id}/end", h.EndSpendLink)
}

// strategyWriter is guard for a workstream write: on the access list, and not with a VIEW grant only.
func (h *MatterWorkHandler) strategyWriter(w http.ResponseWriter, r *http.Request) (*domain.Matter, string, bool) {
	mt, who, ok := h.guard(w, r, actionMatterUpdate, true)
	if !ok {
		return nil, "", false
	}
	counsel, err := h.ms.ListCounsel(r.Context(), mt.MatterID)
	if err != nil {
		h.writeMatterErr(w, "failed to load legal matter", err)
		return nil, "", false
	}
	grants, err := h.ms.ListMatterAccess(r.Context(), mt.MatterID, h.today())
	if err != nil {
		h.writeMatterErr(w, "failed to load legal matter", err)
		return nil, "", false
	}
	if !mt.CanEdit(who, counsel, h.today(), grants...) {
		writeError(w, http.StatusForbidden, domain.ErrMatterViewOnly.Error())
		return nil, "", false
	}
	return mt, who, true
}

func (h *MatterWorkHandler) AddParty(w http.ResponseWriter, r *http.Request) {
	var req domain.AddMatterPartyRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	got, err := h.ws.AddMatterParty(r.Context(), mt.MatterID, req, auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to add party", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

func (h *MatterWorkHandler) EndParty(w http.ResponseWriter, r *http.Request) {
	var req domain.EndMatterPartyRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(h.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	got, err := h.ws.EndMatterParty(r.Context(), mt.MatterID, chi.URLParam(r, "party_id"), req, auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to end party", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (h *MatterWorkHandler) ListMatterParties(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := h.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	list, err := h.ws.ListMatterParties(r.Context(), mt.MatterID)
	if err != nil {
		h.writeMatterErr(w, "failed to list parties", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"parties": list, "count": len(list)})
}

func (h *MatterWorkHandler) AddWorkstream(w http.ResponseWriter, r *http.Request) {
	var req domain.AddWorkstreamRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.strategyWriter(w, r)
	if !ok {
		return
	}
	got, err := h.ws.AddWorkstream(r.Context(), mt.MatterID, req, auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to add workstream", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

func (h *MatterWorkHandler) ChangeWorkstreamStatus(w http.ResponseWriter, r *http.Request) {
	var req domain.WorkstreamStatusRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.strategyWriter(w, r)
	if !ok {
		return
	}
	got, err := h.ws.ChangeWorkstreamStatus(r.Context(), mt.MatterID, chi.URLParam(r, "workstream_id"), req, auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to change workstream status", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (h *MatterWorkHandler) AddWorkstreamNote(w http.ResponseWriter, r *http.Request) {
	var req domain.WorkstreamNoteRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.strategyWriter(w, r)
	if !ok {
		return
	}
	got, err := h.ws.AddWorkstreamNote(r.Context(), mt.MatterID, chi.URLParam(r, "workstream_id"), req, auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to add workstream note", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

func (h *MatterWorkHandler) ListWorkstreams(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := h.guard(w, r, actionMatterRead, true)
	if !ok {
		return
	}
	list, err := h.ws.ListWorkstreams(r.Context(), mt.MatterID)
	if err != nil {
		h.writeMatterErr(w, "failed to list workstreams", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"workstreams": list, "count": len(list)})
}

func (h *MatterWorkHandler) AddSpendLink(w http.ResponseWriter, r *http.Request) {
	var req domain.AddSpendLinkRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	got, err := h.ws.AddSpendLink(r.Context(), mt.MatterID, req, auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to link spend", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

func (h *MatterWorkHandler) EndSpendLink(w http.ResponseWriter, r *http.Request) {
	var req domain.ReasonRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, who, ok := h.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	got, err := h.ws.EndSpendLink(r.Context(), mt.MatterID, chi.URLParam(r, "link_id"), req, auditOf(r, who))
	if err != nil {
		h.writeMatterErr(w, "failed to end spend link", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (h *MatterWorkHandler) ListSpendLinks(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := h.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	list, err := h.ws.ListSpendLinks(r.Context(), mt.MatterID)
	if err != nil {
		h.writeMatterErr(w, "failed to list spend links", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"spend_links": list, "count": len(list)})
}
