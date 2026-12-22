package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Schedule amendments: ACC-07 AmendFutureSchedule and ACC-08 ModifyFutureSchedule (tracker PC-06, SPEC_DEVIATIONS A3).
//
//	POST /v1/accruals/{id}/amend                                    request (If-Match, Idempotency-Key) -> 202 PENDING_APPROVAL
//	POST /v1/prepayments/{id}/modify                                 request (If-Match, Idempotency-Key) -> 202 PENDING_APPROVAL
//	POST /v1/{accruals|prepayments}/{id}/amendments/{aid}/approve    a second person approves -> 200 APPROVED, terms applied
//	POST /v1/{accruals|prepayments}/{id}/amendments/{aid}/reject     reason required -> 200 REJECTED, terms unchanged
//	GET  /v1/{accruals|prepayments}/{id}/amendments                  version history (ExplainScheduleVersion)
//
// ACC-08 §11: "Material manual schedule changes require independent approval". R2R §29 leaves the materiality matrix to
// Finance Control and none exists, so every amendment is approved by someone other than its requester (fail closed). A
// schedule with recognized periods is amended only for a change in estimate (change_class ESTIMATE_CHANGE): the periods
// recognized are preserved and the rest is re-spread (tracker PC-06a); anything else is the Controller's (422).

func (h *Handler) AmendFutureSchedule(w http.ResponseWriter, r *http.Request) {
	var req domain.AmendFutureScheduleRequest
	h.requestScheduleAmendment(w, r, domain.ScheduleKindAccrual, &req, func() (float64, int, string, string) {
		return req.TotalAmount, req.PeriodCount, req.Reason, req.ChangeClass
	})
}

func (h *Handler) ModifyPrepayment(w http.ResponseWriter, r *http.Request) {
	var req domain.ModifyFutureScheduleRequest
	h.requestScheduleAmendment(w, r, domain.ScheduleKindPrepayment, &req, func() (float64, int, string, string) {
		return req.TotalAmount, req.PeriodCount, req.Reason, req.ChangeClass
	})
}

func (h *Handler) ApproveAccrualAmendment(w http.ResponseWriter, r *http.Request) {
	h.decideScheduleAmendment(w, r, domain.ScheduleKindAccrual, true)
}

func (h *Handler) RejectAccrualAmendment(w http.ResponseWriter, r *http.Request) {
	h.decideScheduleAmendment(w, r, domain.ScheduleKindAccrual, false)
}

func (h *Handler) ListAccrualAmendments(w http.ResponseWriter, r *http.Request) {
	h.listScheduleAmendments(w, r, domain.ScheduleKindAccrual)
}

func (h *Handler) ApprovePrepaymentAmendment(w http.ResponseWriter, r *http.Request) {
	h.decideScheduleAmendment(w, r, domain.ScheduleKindPrepayment, true)
}

func (h *Handler) RejectPrepaymentAmendment(w http.ResponseWriter, r *http.Request) {
	h.decideScheduleAmendment(w, r, domain.ScheduleKindPrepayment, false)
}

func (h *Handler) ListPrepaymentAmendments(w http.ResponseWriter, r *http.Request) {
	h.listScheduleAmendments(w, r, domain.ScheduleKindPrepayment)
}

// scheduleKindHandling is what differs between the two kinds at the HTTP edge.
type scheduleKindHandling struct {
	request, approve, view string // authorization actions
	invalidAmount          error
	writeErr               func(http.ResponseWriter, error)
}

func (h *Handler) scheduleKind(kind string) scheduleKindHandling {
	if kind == domain.ScheduleKindPrepayment {
		return scheduleKindHandling{actionPrepaymentModify, actionPrepaymentApprove, actionPrepaymentView,
			domain.ErrInvalidPrepaymentAmount, h.writePrepaymentStoreErr}
	}
	return scheduleKindHandling{actionAccrualAmend, actionAccrualApprove, actionAccrualView,
		domain.ErrInvalidAccrualAmount, h.writeAccrualStoreErr}
}

// scheduleLegalEntity reads the schedule the URL names, for the legal entity its authorization is checked against.
func (h *Handler) scheduleLegalEntity(r *http.Request, kind, scheduleID string) (string, error) {
	if kind == domain.ScheduleKindPrepayment {
		sch, err := h.store.GetPrepaymentSchedule(r.Context(), scheduleID)
		if err != nil {
			return "", err
		}
		return sch.LegalEntityID, nil
	}
	sch, err := h.store.GetAccrualSchedule(r.Context(), scheduleID)
	if err != nil {
		return "", err
	}
	return sch.LegalEntityID, nil
}

// requestScheduleAmendment decodes into req, then records the requested terms as a pending amendment. The checks that
// depend on the schedule's state (status, recognized periods, another pending amendment, If-Match) run in the store under
// the schedule's lock, after the Idempotency-Key lookup, so a retry of a request that succeeded is replayed even if the
// schedule has moved on since.
func (h *Handler) requestScheduleAmendment(w http.ResponseWriter, r *http.Request, kind string, req any, terms func() (float64, int, string, string)) {
	k := h.scheduleKind(kind)
	scheduleID := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	if !decodeJSON(w, r, req) {
		return
	}
	total, periodCount, reason, changeClass := terms()
	if total <= 0 || periodCount < 1 {
		writeError(w, http.StatusBadRequest, "invalid_amount", k.invalidAmount.Error())
		return
	}
	changeClass = strings.TrimSpace(changeClass)
	if !domain.ValidChangeClass(changeClass) {
		writeError(w, http.StatusBadRequest, "invalid_change_class",
			"change_class must be ESTIMATE_CHANGE, ERROR_CORRECTION, POLICY_CHANGE or UNSPECIFIED")
		return
	}
	if changeClass == "" {
		changeClass = domain.ChangeClassUnspecified
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", string(domain.ErrAmendmentReasonRequired))
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	legalEntityID, err := h.scheduleLegalEntity(r, kind, scheduleID)
	if err != nil {
		k.writeErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, k.request); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	a := &domain.ScheduleAmendment{
		AmendmentID: uuid.NewString(), ScheduleKind: kind, ScheduleID: scheduleID,
		TotalAmount: total, PeriodCount: periodCount, Reason: reason, ChangeClass: changeClass,
		ProposedByPrincipalID: principalID, ProposedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	requestHash := requestFingerprint(struct {
		Kind, ScheduleID string
		TotalAmount      float64
		PeriodCount      int
		Reason           string
		ChangeClass      string
	}{kind, scheduleID, total, periodCount, reason, changeClass})
	if _, err := h.store.RequestScheduleAmendment(correlatedFrom(withIfMatch(r), r, ""), a, idempotencyKey, requestHash); err != nil {
		h.writeScheduleAmendmentErr(w, err, k.writeErr)
		return
	}
	writeJSON(w, http.StatusAccepted, a)
}

func (h *Handler) decideScheduleAmendment(w http.ResponseWriter, r *http.Request, kind string, approve bool) {
	k := h.scheduleKind(kind)
	scheduleID, amendmentID := chi.URLParam(r, "id"), chi.URLParam(r, "amendment_id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var req domain.DecideScheduleAmendmentRequest
	if !decodeOptionalJSON(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if !approve && req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", string(domain.ErrAmendmentReasonRequired))
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	legalEntityID, err := h.scheduleLegalEntity(r, kind, scheduleID)
	if err != nil {
		k.writeErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, k.approve); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	requestHash := requestFingerprint(struct {
		Kind, ScheduleID, AmendmentID, Reason string
		Approve                               bool
	}{kind, scheduleID, amendmentID, req.Reason, approve})
	now := time.Now().UTC()
	var a domain.ScheduleAmendment
	if approve {
		_, err = h.store.ApproveScheduleAmendment(correlated(r, ""), kind, scheduleID, amendmentID, principalID, req.Reason, now, &a, idempotencyKey, requestHash)
	} else {
		_, err = h.store.RejectScheduleAmendment(correlated(r, ""), kind, scheduleID, amendmentID, principalID, req.Reason, now, &a, idempotencyKey, requestHash)
	}
	if err != nil {
		h.writeScheduleAmendmentErr(w, err, k.writeErr)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h *Handler) listScheduleAmendments(w http.ResponseWriter, r *http.Request, kind string) {
	k := h.scheduleKind(kind)
	scheduleID := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	legalEntityID, err := h.scheduleLegalEntity(r, kind, scheduleID)
	if err != nil {
		k.writeErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, k.view); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListScheduleAmendments(r.Context(), kind, scheduleID)
	if err != nil {
		k.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// writeScheduleAmendmentErr answers the amendment outcomes and hands everything else to the kind's own writer.
func (h *Handler) writeScheduleAmendmentErr(w http.ResponseWriter, err error, fallback func(http.ResponseWriter, error)) {
	switch {
	case errors.Is(err, domain.ErrScheduleChangeRoutedToController):
		writeError(w, http.StatusUnprocessableEntity, "routed_to_controller", string(domain.ErrScheduleChangeRoutedToController))
	case errors.Is(err, domain.ErrRespreadBalanceNotSpreadable):
		writeError(w, http.StatusUnprocessableEntity, "respread_balance_not_spreadable", string(domain.ErrRespreadBalanceNotSpreadable))
	case errors.Is(err, domain.ErrRespreadNoEligiblePeriods):
		writeError(w, http.StatusUnprocessableEntity, "respread_no_eligible_periods", string(domain.ErrRespreadNoEligiblePeriods))
	case errors.Is(err, domain.ErrRespreadRecognizedOutsideHorizon):
		writeError(w, http.StatusUnprocessableEntity, "respread_recognized_outside_horizon", string(domain.ErrRespreadRecognizedOutsideHorizon))
	case errors.Is(err, domain.ErrScheduleAmendmentPending):
		writeError(w, http.StatusConflict, "schedule_amendment_pending", string(domain.ErrScheduleAmendmentPending))
	case errors.Is(err, domain.ErrScheduleAmendmentNotFound):
		writeError(w, http.StatusNotFound, "schedule_amendment_not_found", string(domain.ErrScheduleAmendmentNotFound))
	case errors.Is(err, domain.ErrScheduleAmendmentNotPending):
		writeError(w, http.StatusConflict, "schedule_amendment_not_pending", string(domain.ErrScheduleAmendmentNotPending))
	case errors.Is(err, domain.ErrScheduleAmendmentStale):
		writeError(w, http.StatusConflict, "schedule_amendment_stale", string(domain.ErrScheduleAmendmentStale))
	case errors.Is(err, domain.ErrScheduleSpreadUndecided):
		writeError(w, http.StatusConflict, "schedule_spread_undecided", string(domain.ErrScheduleSpreadUndecided))
	default:
		fallback(w, err)
	}
}

// decodeOptionalJSON is decodeJSON for a body that may be empty (approve takes an optional note).
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}
