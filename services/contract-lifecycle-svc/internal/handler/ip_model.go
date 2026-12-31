package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// IPModelHandler serves the LEG-11 model additions: priority, ownership history, classes, territories and
// encumbrances. It reuses the IP handler's guard, authorisation and error mapping.
//
// Permissions (the existing LEG-11 actions, per the asset's legal entity):
//   - IP_ASSET_READ    every GET
//   - IP_ASSET_UPDATE  priority, classes, territories
//   - IP_ASSET_DISPOSE ownership changes and encumbrances: they change who holds title or what may be done with it
type IPModelHandler struct {
	*IPHandler
	model store.IPModelStore
}

func NewIPModelHandler(base *IPHandler, model store.IPModelStore) *IPModelHandler {
	return &IPModelHandler{IPHandler: base, model: model}
}

func RegisterIPModelRoutes(r chi.Router, m *IPModelHandler) {
	r.Get("/v1/ip-encumbrances", m.RegisterEncumbrances)
	r.Post("/v1/ip-assets/{id}/priority", withExpectedVersion(m.RecordPriority))
	r.Get("/v1/ip-assets/{id}/ownership", m.ListOwnership)
	r.Post("/v1/ip-assets/{id}/ownership", m.RecordOwnership)
	r.Get("/v1/ip-assets/{id}/classes", m.ListClasses)
	r.Post("/v1/ip-assets/{id}/classes", m.AddClass)
	r.Post("/v1/ip-assets/{id}/classes/{class_id}/withdraw", m.WithdrawClass)
	r.Get("/v1/ip-assets/{id}/territories", m.ListTerritories)
	r.Post("/v1/ip-assets/{id}/territories", m.AddTerritory)
	r.Post("/v1/ip-assets/{id}/territories/{territory_id}/status", m.RecordTerritoryStatus)
	r.Get("/v1/ip-assets/{id}/encumbrances", m.ListEncumbrances)
	r.Post("/v1/ip-assets/{id}/encumbrances", m.AddEncumbrance)
	r.Post("/v1/ip-assets/{id}/encumbrances/{encumbrance_id}/release", m.ReleaseEncumbrance)
}

// writeIPModelErr maps the model's errors. It reports whether err was one of them.
func writeIPModelErr(w http.ResponseWriter, err error) bool {
	var bad domain.InvalidIPFact
	switch {
	case errors.As(err, &bad):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrIPFactEvidenceRequired):
		writeCoded(w, http.StatusBadRequest, "evidence_required", err.Error())
	case errors.Is(err, domain.ErrIPClassNotFound), errors.Is(err, domain.ErrIPTerritoryNotFound), errors.Is(err, domain.ErrIPEncumbranceNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrIPEncumbered):
		writeCoded(w, http.StatusConflict, "encumbered", err.Error())
	case errors.Is(err, domain.ErrIPPriorityAlreadySet):
		writeCoded(w, http.StatusConflict, "priority_already_set", err.Error())
	case errors.Is(err, domain.ErrIPClassDuplicate), errors.Is(err, domain.ErrIPTerritoryDuplicate):
		writeCoded(w, http.StatusConflict, "duplicate", err.Error())
	case errors.Is(err, domain.ErrIPClassWithdrawn), errors.Is(err, domain.ErrIPEncumbranceReleased), errors.Is(err, domain.ErrIPTerritoryFinal),
		errors.Is(err, domain.ErrIPTerritoryTransition):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrIPOwnershipOutOfOrder):
		writeCoded(w, http.StatusUnprocessableEntity, "ownership_out_of_order", err.Error())
	case errors.Is(err, domain.ErrIPOwnerUnchanged), errors.Is(err, domain.ErrIPOriginalOwnerFirst):
		writeCoded(w, http.StatusUnprocessableEntity, "invalid_ownership", err.Error())
	case errors.Is(err, domain.ErrIPPriorityNotApplicable):
		writeCoded(w, http.StatusUnprocessableEntity, "priority_not_applicable", err.Error())
	default:
		return false
	}
	return true
}

func (m *IPModelHandler) fail(w http.ResponseWriter, what string, err error) {
	m.writeIPErr(w, what, err)
}

// RecordPriority records the earlier filing this right claims priority from. Once, against the office's document.
func (m *IPModelHandler) RecordPriority(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordIPPriorityRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		m.writeIPValidation(w, err)
		return
	}
	a, who, ok := m.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	req.CountryCheck = m.checkJurisdiction(r.Context(), who, req.PriorityCountry)
	out, err := m.model.RecordIPPriority(r.Context(), a.AssetID, req, m.today(), auditOf(r, who))
	if err != nil {
		m.fail(w, "failed to record priority", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *IPModelHandler) RecordOwnership(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordIPOwnershipRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		m.writeIPValidation(w, err)
		return
	}
	a, who, ok := m.guard(w, r, actionIPDispose)
	if !ok {
		return
	}
	out, err := m.model.RecordIPOwnership(r.Context(), a.AssetID, req, m.today(), auditOf(r, who))
	if err != nil {
		m.fail(w, "failed to record ownership", err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// ListOwnership returns the ownership history oldest first, and who owns the asset now. Before any change is
// recorded the owner shown is the owning legal entity, marked LEGAL_ENTITY_DEFAULT.
func (m *IPModelHandler) ListOwnership(w http.ResponseWriter, r *http.Request) {
	a, _, ok := m.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := m.model.ListIPOwnership(r.Context(), a.AssetID)
	if err != nil {
		m.fail(w, "failed to list ownership", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ownership": list, "count": len(list), "current_owner": domain.CurrentOwner(a, list)})
}

func (m *IPModelHandler) AddClass(w http.ResponseWriter, r *http.Request) {
	var req domain.AddIPClassRequest
	if !decode(w, r, &req) {
		return
	}
	a, who, ok := m.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	if err := req.Validate(a.IPType); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := m.model.AddIPClass(r.Context(), a.AssetID, req, m.today(), auditOf(r, who))
	if err != nil {
		m.fail(w, "failed to add class", err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (m *IPModelHandler) WithdrawClass(w http.ResponseWriter, r *http.Request) {
	var req domain.WithdrawIPClassRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := m.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	out, err := m.model.WithdrawIPClass(r.Context(), a.AssetID, chi.URLParam(r, "class_id"), req, m.today(), auditOf(r, who))
	if err != nil {
		m.fail(w, "failed to withdraw class", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *IPModelHandler) ListClasses(w http.ResponseWriter, r *http.Request) {
	a, _, ok := m.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := m.model.ListIPClasses(r.Context(), a.AssetID)
	if err != nil {
		m.fail(w, "failed to list classes", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"classes": list, "count": len(list)})
}

func (m *IPModelHandler) AddTerritory(w http.ResponseWriter, r *http.Request) {
	var req domain.AddIPTerritoryRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		m.writeIPValidation(w, err)
		return
	}
	a, who, ok := m.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	req.CodeCheck = m.checkJurisdiction(r.Context(), who, req.Territory)
	out, err := m.model.AddIPTerritory(r.Context(), a.AssetID, req, m.today(), auditOf(r, who))
	if err != nil {
		m.fail(w, "failed to add territory", err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (m *IPModelHandler) RecordTerritoryStatus(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordIPTerritoryStatusRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		m.writeIPValidation(w, err)
		return
	}
	a, who, ok := m.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	out, err := m.model.RecordIPTerritoryStatus(r.Context(), a.AssetID, chi.URLParam(r, "territory_id"), req, m.today(), auditOf(r, who))
	if err != nil {
		m.fail(w, "failed to record territory status", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *IPModelHandler) ListTerritories(w http.ResponseWriter, r *http.Request) {
	a, _, ok := m.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := m.model.ListIPTerritories(r.Context(), a.AssetID)
	if err != nil {
		m.fail(w, "failed to list territories", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"territories": list, "count": len(list)})
}

func (m *IPModelHandler) AddEncumbrance(w http.ResponseWriter, r *http.Request) {
	var req domain.AddIPEncumbranceRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		m.writeIPValidation(w, err)
		return
	}
	a, who, ok := m.guard(w, r, actionIPDispose)
	if !ok {
		return
	}
	out, err := m.model.AddIPEncumbrance(r.Context(), a.AssetID, req, m.today(), auditOf(r, who))
	if err != nil {
		m.fail(w, "failed to add encumbrance", err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (m *IPModelHandler) ReleaseEncumbrance(w http.ResponseWriter, r *http.Request) {
	var req domain.ReleaseIPEncumbranceRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		m.writeIPValidation(w, err)
		return
	}
	a, who, ok := m.guard(w, r, actionIPDispose)
	if !ok {
		return
	}
	out, err := m.model.ReleaseIPEncumbrance(r.Context(), a.AssetID, chi.URLParam(r, "encumbrance_id"), req, m.today(), auditOf(r, who))
	if err != nil {
		m.fail(w, "failed to release encumbrance", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *IPModelHandler) ListEncumbrances(w http.ResponseWriter, r *http.Request) {
	a, _, ok := m.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := m.model.ListIPEncumbrances(r.Context(), a.AssetID)
	if err != nil {
		m.fail(w, "failed to list encumbrances", err)
		return
	}
	active := 0
	for _, e := range list {
		if e.Status == "ACTIVE" {
			active++
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"encumbrances": list, "count": len(list), "active": active})
}

// RegisterEncumbrances lists the entity's encumbrances across its assets. IP_ASSET_READ on the entity.
func (m *IPModelHandler) RegisterEncumbrances(w http.ResponseWriter, r *http.Request) {
	principalID, ok := m.requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	status := r.URL.Query().Get("status")
	if status != "" && status != "ACTIVE" && status != "RELEASED" {
		writeError(w, http.StatusBadRequest, "status must be ACTIVE or RELEASED")
		return
	}
	if err := m.authz.CheckAllowed(r.Context(), principalID, entity, actionIPRead); err != nil {
		m.writeAuthzErr(w, err)
		return
	}
	list, err := m.model.ListRegisterEncumbrances(r.Context(), entity, status)
	if err != nil {
		m.fail(w, "failed to list encumbrances", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"encumbrances": list, "count": len(list)})
}
