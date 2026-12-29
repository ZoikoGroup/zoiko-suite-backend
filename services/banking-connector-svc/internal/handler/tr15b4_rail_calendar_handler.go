package handler

// Rail calendar profiles and the execution-date eligibility check (tracker TR-15b4a; CTO directive ZS-FIN-CTO-003 Q4;
// SPEC_DEVIATIONS B19).
//
//	GET  /v1/banking/rail-calendars                       list (BANKING_RAIL_CALENDAR_READ)
//	POST /v1/banking/rail-calendars                       propose (BANKING_RAIL_CALENDAR_MANAGE; Idempotency-Key)
//	GET  /v1/banking/rail-calendars/eligibility           decide one execution date (READ, or an internal system call)
//	GET  /v1/banking/rail-calendars/{id}                  read
//	POST /v1/banking/rail-calendars/{id}/approve|reject   decide (BANKING_RAIL_CALENDAR_APPROVE; never the proposer)
//	POST /v1/banking/rail-calendars/{id}/revoke           withdraw an active profile (BANKING_RAIL_CALENDAR_APPROVE)
//
// The facts are a tenant's bank and rail facts, not one legal entity's, so the actions are decided at authorization-svc's
// platform scope, as treasury-svc's FX rates are.

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/clients"
	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

// Rail calendar actions (access-control-svc migration 000085). Proposing is STANDARD; approving, rejecting and revoking
// decide what every payment of the bank and currency is checked against, so they are HIGH.
const (
	BANKING_RAIL_CALENDAR_MANAGE  = "BANKING_RAIL_CALENDAR_MANAGE"
	BANKING_RAIL_CALENDAR_APPROVE = "BANKING_RAIL_CALENDAR_APPROVE"
	BANKING_RAIL_CALENDAR_READ    = "BANKING_RAIL_CALENDAR_READ"
	// railPlatformScope is authorization-svc's platform-level sentinel (its validation.go PlatformScopeSentinel).
	railPlatformScope = "PLATFORM"
)

var railCurrencyParamRe = regexp.MustCompile(`^[A-Z]{3}$`)

// RailCalendarHandler serves the rail calendar routes.
type RailCalendarHandler struct {
	*Handler
	rails store.RailCalendarStore
	now   func() time.Time
}

// RegisterRailCalendarRoutes mounts the rail calendar routes. The REF-10 client is the handler's (WithHolidayCalendars).
func RegisterRailCalendarRoutes(r chi.Router, h *Handler, st store.RailCalendarStore) {
	rh := &RailCalendarHandler{Handler: h, rails: st, now: time.Now}
	r.Get("/v1/banking/rail-calendars", rh.List)
	r.Post("/v1/banking/rail-calendars", rh.Propose)
	r.Get("/v1/banking/rail-calendars/eligibility", rh.Eligibility)
	r.Get("/v1/banking/rail-calendars/{id}", rh.Get)
	r.Post("/v1/banking/rail-calendars/{id}/approve", rh.Approve)
	r.Post("/v1/banking/rail-calendars/{id}/reject", rh.Reject)
	r.Post("/v1/banking/rail-calendars/{id}/revoke", rh.Revoke)
}

func (h *RailCalendarHandler) writeRailErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrRailProfileInvalid):
		writeErrorCode(w, http.StatusBadRequest, "invalid_rail_calendar", err.Error())
	case errors.Is(err, domain.ErrRailDateInvalid):
		writeErrorCode(w, http.StatusBadRequest, "invalid_execution_date", err.Error())
	case errors.Is(err, domain.ErrHolidayCalendarMismatch):
		writeErrorCode(w, http.StatusUnprocessableEntity, "holiday_calendar_mismatch", err.Error())
	case errors.Is(err, clients.ErrHolidayCalendarNotFound):
		writeErrorCode(w, http.StatusUnprocessableEntity, "holiday_calendar_not_found", err.Error())
	case errors.Is(err, domain.ErrHolidayCalendarUnavailable):
		writeErrorCode(w, http.StatusServiceUnavailable, "holiday_calendar_unavailable", err.Error())
	case errors.Is(err, domain.ErrRailProfileNotFound):
		writeErrorCode(w, http.StatusNotFound, "rail_calendar_not_found", err.Error())
	case errors.Is(err, domain.ErrRailProfileNotPending):
		writeErrorCode(w, http.StatusConflict, "rail_calendar_decided", err.Error())
	case errors.Is(err, domain.ErrRailProfileNotRevocable):
		writeErrorCode(w, http.StatusConflict, "rail_calendar_not_active", err.Error())
	case errors.Is(err, domain.ErrRailProfileSelfApproval):
		writeErrorCode(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, domain.ErrRailProfileOverlap):
		writeErrorCode(w, http.StatusConflict, "rail_calendar_overlap", err.Error())
	case errors.Is(err, domain.ErrRailProfileSupersede):
		writeErrorCode(w, http.StatusConflict, "rail_calendar_supersede_invalid", err.Error())
	case errors.Is(err, domain.ErrRailProfileRequestReused):
		writeErrorCode(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	default:
		h.logger.Error("rail calendar operation failed", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
	}
}

// authorizeRail checks a principal's action at the platform scope; on failure it has written the answer.
func (h *RailCalendarHandler) authorizeRail(w http.ResponseWriter, r *http.Request, action string) (string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, railPlatformScope, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return principalID, true
}

func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return false
	}
	return true
}

type proposeRailCalendarBody struct {
	BankIdentifier         string   `json:"bank_identifier"`
	CurrencyCode           string   `json:"currency_code"`
	RailCode               string   `json:"rail_code"`
	Availability           string   `json:"availability"`
	Timezone               string   `json:"timezone"`
	CutoffTime             string   `json:"cutoff_time"`
	ValueDateGuaranteed    *bool    `json:"value_date_guaranteed"`
	HolidayCalendarCode    string   `json:"holiday_calendar_code"`
	HolidayCalendarVersion int      `json:"holiday_calendar_version"`
	HolidayCalendarDigest  string   `json:"holiday_calendar_digest"`
	ClosureDates           []string `json:"closure_dates"`
	EffectiveFrom          string   `json:"effective_from"`
	EffectiveTo            string   `json:"effective_to"`
	SupersedesProfileID    string   `json:"supersedes_profile_id"`
	EvidenceRef            string   `json:"evidence_ref"`
	Reason                 string   `json:"reason"`
}

// Propose — POST /v1/banking/rail-calendars. 201 when proposed now; 200 with the first proposal on a retry.
func (h *RailCalendarHandler) Propose(w http.ResponseWriter, r *http.Request) {
	var req proposeRailCalendarBody
	if !decodeStrict(w, r, &req) {
		return
	}
	principalID, ok := h.authorizeRail(w, r, BANKING_RAIL_CALENDAR_MANAGE)
	if !ok {
		return
	}
	if req.ValueDateGuaranteed == nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_rail_calendar", "value_date_guaranteed is required: whether the rail guarantees the requested value date is never assumed")
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	p := domain.ProposeRailCalendarParams{
		TenantID: tenantID, BankIdentifier: req.BankIdentifier, CurrencyCode: req.CurrencyCode, RailCode: req.RailCode,
		Availability: req.Availability, Timezone: req.Timezone, CutoffTime: req.CutoffTime, ValueDateGuaranteed: *req.ValueDateGuaranteed,
		HolidayCalendarCode: req.HolidayCalendarCode, HolidayCalendarVersion: req.HolidayCalendarVersion, HolidayCalendarDigest: req.HolidayCalendarDigest,
		ClosureDates: req.ClosureDates, EffectiveFrom: req.EffectiveFrom, EffectiveTo: req.EffectiveTo, SupersedesProfileID: req.SupersedesProfileID,
		EvidenceRef: req.EvidenceRef, Reason: req.Reason, ProposedBy: principalID, RequestKey: r.Header.Get("Idempotency-Key"),
	}
	p.Normalize()
	if err := p.Validate(); err != nil {
		h.writeRailErr(w, err)
		return
	}
	var snap *domain.HolidayCalendarSnapshot
	if p.Availability == domain.RailBusinessDays {
		if h.holidays == nil {
			writeErrorCode(w, http.StatusServiceUnavailable, "holiday_calendar_unavailable", domain.ErrHolidayCalendarUnavailable.Error())
			return
		}
		s, err := h.holidays.CalendarVersion(r.Context(), tenantID, principalID, r.Header.Get("X-Correlation-ID"), p.HolidayCalendarCode, p.HolidayCalendarVersion)
		if err != nil {
			h.writeRailErr(w, err)
			return
		}
		snap = s
	}
	out, created, err := h.rails.ProposeRailCalendarProfile(r.Context(), p, snap)
	if err != nil {
		h.writeRailErr(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, out)
}

// List — GET /v1/banking/rail-calendars?bank_identifier=&currency_code=&status=.
func (h *RailCalendarHandler) List(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.authorizeRail(w, r, BANKING_RAIL_CALENDAR_READ); !ok {
		return
	}
	q := r.URL.Query()
	status := strings.ToUpper(strings.TrimSpace(q.Get("status")))
	switch status {
	case "", domain.RailProfilePending, domain.RailProfileActive, domain.RailProfileRejected, domain.RailProfileRevoked, domain.RailProfileSuperseded:
	default:
		writeErrorCode(w, http.StatusBadRequest, "invalid_status", "status must be PENDING_APPROVAL, ACTIVE, REJECTED, REVOKED or SUPERSEDED")
		return
	}
	list, err := h.rails.ListRailCalendarProfiles(r.Context(), middleware.GetTenantID(r.Context()),
		strings.TrimSpace(q.Get("bank_identifier")), strings.ToUpper(strings.TrimSpace(q.Get("currency_code"))), status)
	if err != nil {
		h.writeRailErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": list})
}

// Get — GET /v1/banking/rail-calendars/{id}.
func (h *RailCalendarHandler) Get(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.authorizeRail(w, r, BANKING_RAIL_CALENDAR_READ); !ok {
		return
	}
	p, err := h.rails.GetRailCalendarProfile(r.Context(), middleware.GetTenantID(r.Context()), chi.URLParam(r, "id"))
	if err != nil {
		h.writeRailErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

type railDecisionBody struct {
	Note   string `json:"note"`
	Reason string `json:"reason"`
}

// Approve — POST /v1/banking/rail-calendars/{id}/approve {"note"}: the profile becomes ACTIVE (and the one it supersedes
// SUPERSEDED, in the same transaction).
func (h *RailCalendarHandler) Approve(w http.ResponseWriter, r *http.Request) {
	var req railDecisionBody
	if !decodeStrict(w, r, &req) {
		return
	}
	principalID, ok := h.authorizeRail(w, r, BANKING_RAIL_CALENDAR_APPROVE)
	if !ok {
		return
	}
	p, err := h.rails.ApproveRailCalendarProfile(r.Context(), middleware.GetTenantID(r.Context()), chi.URLParam(r, "id"), principalID, strings.TrimSpace(req.Note))
	if err != nil {
		h.writeRailErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// Reject — POST /v1/banking/rail-calendars/{id}/reject {"note"} (required).
func (h *RailCalendarHandler) Reject(w http.ResponseWriter, r *http.Request) {
	var req railDecisionBody
	if !decodeStrict(w, r, &req) {
		return
	}
	principalID, ok := h.authorizeRail(w, r, BANKING_RAIL_CALENDAR_APPROVE)
	if !ok {
		return
	}
	note := strings.TrimSpace(req.Note)
	if note == "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_rail_calendar", "a rejection needs a note")
		return
	}
	p, err := h.rails.RejectRailCalendarProfile(r.Context(), middleware.GetTenantID(r.Context()), chi.URLParam(r, "id"), principalID, note)
	if err != nil {
		h.writeRailErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// Revoke — POST /v1/banking/rail-calendars/{id}/revoke {"reason"} (required): from now on no date is eligible under it.
func (h *RailCalendarHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	var req railDecisionBody
	if !decodeStrict(w, r, &req) {
		return
	}
	principalID, ok := h.authorizeRail(w, r, BANKING_RAIL_CALENDAR_APPROVE)
	if !ok {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		writeErrorCode(w, http.StatusBadRequest, "invalid_rail_calendar", "a revocation needs a reason")
		return
	}
	p, err := h.rails.RevokeRailCalendarProfile(r.Context(), middleware.GetTenantID(r.Context()), chi.URLParam(r, "id"), principalID, reason)
	if err != nil {
		h.writeRailErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// Eligibility — GET /v1/banking/rail-calendars/eligibility?bank_identifier=&currency_code=&execution_date=YYYY-MM-DD.
// 200 with the decision whether or not the date is eligible: a refused date is an answer (reason, detail and the
// profile and holiday calendar applied), never rolled to another date. treasury-svc asks it at approval and dispatch as
// an internal system call; a person needs BANKING_RAIL_CALENDAR_READ. The clock is the service's own: a caller cannot
// ask "as of" another time.
func (h *RailCalendarHandler) Eligibility(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeRead(w, r, railPlatformScope, BANKING_RAIL_CALENDAR_READ) {
		return
	}
	q := r.URL.Query()
	bank := strings.TrimSpace(q.Get("bank_identifier"))
	ccy := strings.ToUpper(strings.TrimSpace(q.Get("currency_code")))
	date := strings.TrimSpace(q.Get("execution_date"))
	if bank == "" || !railCurrencyParamRe.MatchString(ccy) {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "bank_identifier and an ISO 4217 currency_code are required")
		return
	}
	if _, err := domain.ParseExecutionDate(date); err != nil {
		h.writeRailErr(w, err)
		return
	}
	covering, anyActive, err := h.rails.RailCalendarProfilesFor(r.Context(), middleware.GetTenantID(r.Context()), bank, ccy, date)
	if err != nil {
		h.writeRailErr(w, err)
		return
	}
	dec, err := domain.DecideRailDate(covering, anyActive, bank, ccy, date, h.now())
	if err != nil {
		h.writeRailErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, dec)
}
