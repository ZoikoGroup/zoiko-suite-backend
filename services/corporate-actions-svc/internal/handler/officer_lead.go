package handler

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// OfficerLeadHandler serves the term-notice lead profiles. They are tenant policy per legal entity, so the entity
// named in the request is the one authorization is checked against.
type OfficerLeadHandler struct {
	*OfficerRegisterHandler
	leads store.OfficerLeadStore
}

func NewOfficerLeadHandler(o *OfficerRegisterHandler, ls store.OfficerLeadStore) *OfficerLeadHandler {
	return &OfficerLeadHandler{OfficerRegisterHandler: o, leads: ls}
}

func RegisterOfficerLeadRoutes(r chi.Router, l *OfficerLeadHandler) {
	r.Post("/v1/officer-lead-profiles", l.Set)
	r.Get("/v1/officer-lead-profiles", l.List)
}

// Set appends the next version of an entity's profile: OFFICER_APPOINTMENT_RECORD on the entity.
func (l *OfficerLeadHandler) Set(w http.ResponseWriter, r *http.Request) {
	var req domain.SetOfficerLeadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := l.authorize(w, r, req.LegalEntityID, actionOfficerRecord)
	if !ok {
		return
	}
	got, err := l.leads.SetOfficerLeadProfile(r.Context(), req, principalID)
	if err != nil {
		l.logger.Error("failed to set the term-notice lead", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to set the term-notice lead")
		return
	}
	writeJSON(w, http.StatusCreated, got)
}

// List returns the entity's current profile, or every version with history=true: OFFICER_REGISTER_READ on the entity.
func (l *OfficerLeadHandler) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if _, ok := l.authorize(w, r, entity, actionOfficerRegisterRd); !ok {
		return
	}
	history, _ := strconv.ParseBool(q.Get("history"))
	list, err := l.leads.ListOfficerLeadProfiles(r.Context(), entity, history)
	if err != nil {
		l.logger.Error("failed to list term-notice leads", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to list term-notice leads")
		return
	}
	resp := map[string]interface{}{"profiles": list, "count": len(list)}
	if len(list) == 0 {
		resp["lead"] = "NOT_CONFIGURED"
		resp["note"] = "no early term-ending notice is sent until a profile is set"
	}
	writeJSON(w, http.StatusOK, resp)
}
