package handler

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// LeadHandler serves the renewal lead-time profiles. They are tenant policy per legal entity, so the entity named in
// the request is the one authorization is checked against.
type LeadHandler struct {
	*Handler
	leads store.PermitLeadStore
}

func NewLeadHandler(h *Handler, ls store.PermitLeadStore) *LeadHandler {
	return &LeadHandler{Handler: h, leads: ls}
}

func RegisterLeadRoutes(r chi.Router, l *LeadHandler) {
	r.Post("/v1/permit-lead-profiles", l.Set)
	r.Get("/v1/permit-lead-profiles", l.List)
}

// Set appends the next version of a profile: PERMIT_UPDATE on the entity.
func (l *LeadHandler) Set(w http.ResponseWriter, r *http.Request) {
	var req domain.SetLeadProfileRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if !l.checkAllowed(w, r, principalID, req.LegalEntityID, ActionPermitUpdate) {
		return
	}
	req.JurisdictionCheck = l.checkJurisdiction(r.Context(), principalID, req.JurisdictionID)
	got, err := l.leads.SetPermitLeadProfile(r.Context(), req, principalID)
	if err != nil {
		l.writeErr(w, "failed to set the lead profile", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

// List returns the entity's current profiles, or every version with history=true: PERMIT_READ on the entity.
func (l *LeadHandler) List(w http.ResponseWriter, r *http.Request) {
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if !l.checkAllowed(w, r, principalID, entity, ActionPermitRead) {
		return
	}
	history, _ := strconv.ParseBool(q.Get("history"))
	list, err := l.leads.ListPermitLeadProfiles(r.Context(), entity, history)
	if err != nil {
		l.writeErr(w, "failed to list lead profiles", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"profiles": list, "count": len(list),
		"default_renewal_lead_days": domain.DefaultRenewalLeadDays, "default_applies_when": "no profile covers the permit's jurisdiction or the entity"})
}

func (l *LeadHandler) writeErr(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, domain.ErrTenantMissing) {
		writeError(w, http.StatusUnauthorized, "tenant scope missing")
		return
	}
	l.logger.Error(what, zap.Error(err))
	writeError(w, http.StatusInternalServerError, what)
}
