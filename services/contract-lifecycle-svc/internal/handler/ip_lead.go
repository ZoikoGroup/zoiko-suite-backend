package handler

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// IPLeadHandler serves the IP renewal lead-time profiles. They are tenant policy per legal entity, so the entity
// named in the request is the one authorization is checked against.
type IPLeadHandler struct {
	*Handler
	leads store.IPLeadStore
}

func NewIPLeadHandler(h *Handler, ls store.IPLeadStore) *IPLeadHandler {
	return &IPLeadHandler{Handler: h, leads: ls}
}

func RegisterIPLeadRoutes(r chi.Router, l *IPLeadHandler) {
	r.Post("/v1/ip-lead-profiles", l.Set)
	r.Get("/v1/ip-lead-profiles", l.List)
}

// Set appends the next version of a profile: IP_ASSET_UPDATE on the entity.
func (l *IPLeadHandler) Set(w http.ResponseWriter, r *http.Request) {
	var req domain.SetIPLeadProfileRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := l.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := l.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionIPUpdate); err != nil {
		l.writeAuthzErr(w, err)
		return
	}
	req.JurisdictionCheck = l.checkJurisdiction(r.Context(), principalID, req.JurisdictionID)
	got, err := l.leads.SetIPLeadProfile(r.Context(), req, principalID)
	if err != nil {
		l.writeLeadErr(w, "failed to set the lead profile", err)
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

// List returns the entity's current profiles, or every version with history=true: IP_ASSET_READ on the entity.
func (l *IPLeadHandler) List(w http.ResponseWriter, r *http.Request) {
	principalID, ok := l.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if err := l.authz.CheckAllowed(r.Context(), principalID, entity, actionIPRead); err != nil {
		l.writeAuthzErr(w, err)
		return
	}
	history, _ := strconv.ParseBool(q.Get("history"))
	list, err := l.leads.ListIPLeadProfiles(r.Context(), entity, history)
	if err != nil {
		l.writeLeadErr(w, "failed to list lead profiles", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"profiles": list, "count": len(list),
		"default_renewal_lead_days": domain.DefaultIPRenewalLeadDays, "default_applies_when": "no profile covers the asset's jurisdiction or the entity"})
}

func (l *IPLeadHandler) writeLeadErr(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, domain.ErrTenantMissing) {
		writeError(w, http.StatusUnauthorized, "tenant scope missing")
		return
	}
	writeError(w, http.StatusInternalServerError, what)
}
