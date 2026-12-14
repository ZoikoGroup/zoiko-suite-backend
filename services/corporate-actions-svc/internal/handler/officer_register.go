package handler

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// LEG-02 Director / Officer Register. Recording an appointment records a statutory office relationship only: it
// never creates an IAM role or grants application access.
const (
	actionOfficerPropose    = "OFFICER_APPOINTMENT_PROPOSE"
	actionOfficerApprove    = "OFFICER_APPOINTMENT_APPROVE"
	actionOfficerRecord     = "OFFICER_APPOINTMENT_RECORD"
	actionOfficerResignRec  = "OFFICER_RESIGNATION_RECORD"
	actionOfficerRemove     = "OFFICER_REMOVE"
	actionOfficerFilingRec  = "OFFICER_FILING_RECORD"
	actionOfficerRegisterRd = "OFFICER_REGISTER_READ"
)

type OfficerRegisterHandler struct {
	*Handler
	officers store.OfficerRegisterStore
}

func NewOfficerRegister(base *Handler, officers store.OfficerRegisterStore) *OfficerRegisterHandler {
	return &OfficerRegisterHandler{Handler: base, officers: officers}
}

func RegisterOfficerRegisterRoutes(r chi.Router, h *OfficerRegisterHandler) {
	r.Route("/v1/officers", func(r chi.Router) {
		r.Post("/", h.ProposeAppointment)
		r.Get("/", h.ListOfficers)
		r.Get("/{id}", h.GetOfficeHolder)
		r.Get("/{id}/evidence", h.GetAppointmentEvidence)
		r.Post("/{id}/approve", h.ApproveAppointment)
		r.Post("/{id}/appoint", h.RecordAppointment)
		r.Post("/{id}/resign", h.RecordResignation)
		r.Post("/{id}/remove", h.RemoveOfficer)
		r.Post("/{id}/filings", h.RecordFiling)
	})
	r.Get("/v1/board", h.ListBoardAsOf)
}

func (h *OfficerRegisterHandler) officerErr(w http.ResponseWriter, err error, what string) {
	switch {
	case errors.Is(err, domain.ErrOfficerNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrOfficerWrongStatus), errors.Is(err, domain.ErrOfficerOverlap):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrSelfApprovalNotAllowed):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrOfficerBasisMissing), errors.Is(err, domain.ErrOfficerDate):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.logger.Error(what, zap.Error(err))
		writeError(w, http.StatusInternalServerError, what)
	}
}

func (h *OfficerRegisterHandler) emit(r *http.Request, eventType, id, entityID, principalID string, payload interface{}) {
	_ = h.publisher.Publish(r.Context(), events.PublishParams{
		EventType: eventType, ActionID: id, TenantID: middleware.GetTenantID(r.Context()),
		LegalEntityID: entityID, ActorID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID"), Payload: payload,
	})
}

func (h *OfficerRegisterHandler) authorize(w http.ResponseWriter, r *http.Request, entityID, action string) (string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return principalID, true
}

// load fetches the appointment and authorises the action against its legal entity.
func (h *OfficerRegisterHandler) load(w http.ResponseWriter, r *http.Request, action string) (*domain.OfficerAppointment, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	a, err := h.officers.GetAppointment(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.officerErr(w, err, "failed to get officer appointment")
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, a.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, "", false
	}
	return a, principalID, true
}

func (h *OfficerRegisterHandler) ProposeAppointment(w http.ResponseWriter, r *http.Request) {
	var req domain.ProposeAppointmentRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := h.authorize(w, r, req.LegalEntityID, actionOfficerPropose)
	if !ok {
		return
	}
	if req.ResolutionID != "" && !h.verifyResolution(w, r, principalID, req.ResolutionID, req.LegalEntityID) {
		return
	}
	a := &domain.OfficerAppointment{
		LegalEntityID: req.LegalEntityID, PersonID: req.PersonID, OfficeCategory: req.OfficeCategory,
		OfficeTitle: req.OfficeTitle, TermStart: req.TermStart, TermEnd: req.TermEnd, ResolutionID: req.ResolutionID,
		CreatedBy: principalID,
	}
	if err := h.officers.ProposeAppointment(r.Context(), a); err != nil {
		h.officerErr(w, err, "failed to propose the appointment")
		return
	}
	h.emit(r, "office_appointment.proposed", a.AppointmentID, a.LegalEntityID, principalID, a)
	writeJSON(w, http.StatusCreated, a)
}

func (h *OfficerRegisterHandler) ApproveAppointment(w http.ResponseWriter, r *http.Request) {
	var req domain.ApproveAppointmentRequest
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	existing, principalID, ok := h.load(w, r, actionOfficerApprove)
	if !ok {
		return
	}
	// The basis being relied on, supplied now or already on the record, must be a PASSED resolution of this entity.
	basis := req.ResolutionID
	if basis == "" {
		basis = existing.ResolutionID
	}
	if basis != "" && !h.verifyResolution(w, r, principalID, basis, existing.LegalEntityID) {
		return
	}
	a, err := h.officers.ApproveAppointment(r.Context(), existing.AppointmentID, principalID, req.ResolutionID)
	if err != nil {
		h.officerErr(w, err, "failed to approve the appointment")
		return
	}
	h.emit(r, "office_appointment.approved", a.AppointmentID, a.LegalEntityID, principalID, a)
	writeJSON(w, http.StatusOK, a)
}

func (h *OfficerRegisterHandler) RecordAppointment(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordAppointmentRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionOfficerRecord)
	if !ok {
		return
	}
	a, err := h.officers.RecordAppointment(r.Context(), existing.AppointmentID, principalID, req.ConsentRef)
	if err != nil {
		h.officerErr(w, err, "failed to record the appointment")
		return
	}
	h.emit(r, "office_appointment.recorded", a.AppointmentID, a.LegalEntityID, principalID, a)
	writeJSON(w, http.StatusOK, a)
}

func (h *OfficerRegisterHandler) RecordResignation(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordResignationRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionOfficerResignRec)
	if !ok {
		return
	}
	a, err := h.officers.RecordResignation(r.Context(), existing.AppointmentID, principalID, req)
	if err != nil {
		h.officerErr(w, err, "failed to record the resignation")
		return
	}
	h.emit(r, "officer.resigned", a.AppointmentID, a.LegalEntityID, principalID, a)
	writeJSON(w, http.StatusOK, a)
}

func (h *OfficerRegisterHandler) RemoveOfficer(w http.ResponseWriter, r *http.Request) {
	var req domain.RemoveOfficerRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionOfficerRemove)
	if !ok {
		return
	}
	if !h.verifyResolution(w, r, principalID, req.ResolutionID, existing.LegalEntityID) {
		return
	}
	a, err := h.officers.RemoveOfficer(r.Context(), existing.AppointmentID, principalID, req)
	if err != nil {
		h.officerErr(w, err, "failed to record the removal")
		return
	}
	h.emit(r, "officer.removed", a.AppointmentID, a.LegalEntityID, principalID, a)
	writeJSON(w, http.StatusOK, a)
}

func (h *OfficerRegisterHandler) RecordFiling(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordFilingRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionOfficerFilingRec)
	if !ok {
		return
	}
	f, err := h.officers.RecordFiling(r.Context(), existing.AppointmentID, principalID, req)
	if err != nil {
		h.officerErr(w, err, "failed to record the filing")
		return
	}
	h.emit(r, "office_filing.recorded", f.FilingID, existing.LegalEntityID, principalID, f)
	writeJSON(w, http.StatusCreated, f)
}

func (h *OfficerRegisterHandler) GetOfficeHolder(w http.ResponseWriter, r *http.Request) {
	a, _, ok := h.load(w, r, actionOfficerRegisterRd)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h *OfficerRegisterHandler) GetAppointmentEvidence(w http.ResponseWriter, r *http.Request) {
	a, _, ok := h.load(w, r, actionOfficerRegisterRd)
	if !ok {
		return
	}
	ev, err := h.officers.GetEvidence(r.Context(), a.AppointmentID)
	if err != nil {
		h.officerErr(w, err, "failed to get the appointment evidence")
		return
	}
	writeJSON(w, http.StatusOK, ev)
}

// ListOfficers lists appointments. With as_of it returns who held office on that date, by tenure.
func (h *OfficerRegisterHandler) ListOfficers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entityID := q.Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionOfficerRegisterRd); !ok {
		return
	}
	if q.Get("as_of") != "" {
		asOf, ok := asOfParam(w, r)
		if !ok {
			return
		}
		held, err := h.officers.ListHeldAsOf(r.Context(), entityID, q.Get("office_category"), asOf)
		if err != nil {
			h.officerErr(w, err, "failed to list officers")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"as_of": asOf, "officers": held, "count": len(held)})
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	list, err := h.officers.ListAppointments(r.Context(), domain.OfficerFilter{LegalEntityID: entityID,
		PersonID: q.Get("person_id"), OfficeCategory: q.Get("office_category"), Status: q.Get("status")}, limit, offset)
	if err != nil {
		h.officerErr(w, err, "failed to list officers")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"officers": list, "count": len(list)})
}

// ListBoardAsOf lists the directors who held office on a date.
func (h *OfficerRegisterHandler) ListBoardAsOf(w http.ResponseWriter, r *http.Request) {
	entityID := r.URL.Query().Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	asOf, ok := asOfParam(w, r)
	if !ok {
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionOfficerRegisterRd); !ok {
		return
	}
	board, err := h.officers.ListHeldAsOf(r.Context(), entityID, string(domain.OfficeDirector), asOf)
	if err != nil {
		h.officerErr(w, err, "failed to list the board")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"legal_entity_id": entityID, "as_of": asOf, "directors": board, "count": len(board)})
}
