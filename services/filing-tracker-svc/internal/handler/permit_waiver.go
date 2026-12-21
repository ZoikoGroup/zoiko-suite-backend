package handler

import (
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"zoiko.io/filing-tracker-svc/internal/domain"
)

// WaiveCondition records that the authority waived or removed a condition, against its evidence. Final, so it needs
// the same authority as a status change (PERMIT_STATUS_CHANGE); no new permission action is introduced.
func (p *PermitHandler) WaiveCondition(w http.ResponseWriter, r *http.Request) {
	if p.waiver == nil {
		writeError(w, http.StatusNotImplemented, "condition waiver is not available")
		return
	}
	var req domain.WaiveConditionRequest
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
	c, err := p.waiver.WaivePermitCondition(r.Context(), pm.PermitID, chi.URLParam(r, "condition_id"), req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to waive condition", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// RenewalSchedule lists the entity's live permits by expiry with the date each renewal notice falls due. The dates
// are the register's own; they are not the authority's word on validity (date_basis is DATE_ONLY).
func (p *PermitHandler) RenewalSchedule(w http.ResponseWriter, r *http.Request) {
	if p.waiver == nil {
		writeError(w, http.StatusNotImplemented, "renewal schedule is not available")
		return
	}
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if !p.checkAllowed(w, r, principalID, entity, ActionPermitRead) {
		return
	}
	days := 0
	if v := r.URL.Query().Get("within_days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 3650 {
			writeError(w, http.StatusBadRequest, "within_days must be between 1 and 3650")
			return
		}
		days = n
	}
	list, err := p.waiver.ListRenewalSchedule(r.Context(), entity, p.todayStr(), days)
	if err != nil {
		p.writePermitErr(w, "failed to list the renewal schedule", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"schedule": list, "count": len(list), "authority_verified": false})
}
