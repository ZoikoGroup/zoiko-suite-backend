package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
)

// Two-person resolution of an ambiguous (PENDING_UNKNOWN) attempt: tracker PY-03, CTO directive ZS-FIN-CTO-002 P1,
// SPEC_DEVIATIONS B19.
//
//	POST /bnk06/attempts/{id}/resolve-ambiguous                       propose (202; 200 for a repeat of the same proposal)
//	POST /bnk06/attempts/{id}/resolution-proposals/{pid}/confirm      a second person confirms: the attempt is resolved
//	POST /bnk06/attempts/{id}/resolution-proposals/{pid}/decline      a second person declines: the attempt stays unknown
//	GET  /bnk06/attempts/{id}/resolution-proposals                    the proposals and their reviews
//
// Proposing and reviewing both need PAYMENT_ATTEMPT_RESOLVE on the attempt's legal entity; the reviewer must be neither
// the payment's creator nor the proposer. Only a confirmation publishes the outcome event (once).

// writeReviewErr maps the review's errors; anything unknown is a store outage (503), never an assumed success.
func (h *Handler) writeReviewErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, domain.ErrAttemptNotFound):
		writeErrorCode(w, http.StatusNotFound, "attempt_not_found", "payment initiation attempt not found")
	case errors.Is(err, domain.ErrResolutionProposalNotFound):
		writeErrorCode(w, http.StatusNotFound, "resolution_proposal_not_found", err.Error())
	case errors.Is(err, domain.ErrResolverIsCreator), errors.Is(err, domain.ErrReviewerIsProposer), errors.Is(err, domain.ErrReviewerIsCreator):
		writeErrorCode(w, http.StatusForbidden, "segregation_of_duties", err.Error())
	case errors.Is(err, domain.ErrInvalidTransition):
		writeErrorCode(w, http.StatusConflict, "invalid_transition", "attempt is not PENDING_UNKNOWN")
	case errors.Is(err, domain.ErrResolutionPendingReview):
		writeErrorCode(w, http.StatusConflict, "resolution_pending_review", err.Error())
	case errors.Is(err, domain.ErrResolutionProposalDecided):
		writeErrorCode(w, http.StatusConflict, "resolution_proposal_decided", err.Error())
	case errors.Is(err, domain.ErrResolutionProposalStale):
		writeErrorCode(w, http.StatusConflict, "resolution_proposal_stale", err.Error())
	default:
		h.log.Error(op+": store unavailable", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
	}
}

// reviewTarget authenticates the caller, loads the attempt and checks PAYMENT_ATTEMPT_RESOLVE on its legal entity.
func (h *Handler) reviewTarget(w http.ResponseWriter, r *http.Request, action string) (*domain.PaymentInitiationAttempt, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	a, ok := h.fetchAttemptForAuth(w, r, chi.URLParam(r, "attemptID"))
	if !ok {
		return nil, "", false
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, action) {
		return nil, "", false
	}
	return a, principalID, true
}

// ProposeResolution records an independent resolver's proposed outcome with its evidence. The attempt does not change
// and nothing is published until a second person confirms it.
func (h *Handler) ProposeResolution(w http.ResponseWriter, r *http.Request) {
	var req domain.ResolveAmbiguousRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	req, err := domain.NormalizeResolution(req)
	if err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_resolution", err.Error())
		return
	}
	a, principalID, ok := h.reviewTarget(w, r, PaymentAttemptResolve)
	if !ok {
		return
	}
	if principalID == a.CreatedByPrincipalID {
		writeErrorCode(w, http.StatusForbidden, "segregation_of_duties", domain.ErrResolverIsCreator.Error())
		return
	}
	p, replayed, err := h.store.ProposeResolution(r.Context(), a.AttemptID, req, principalID)
	if err != nil {
		h.writeReviewErr(w, "ProposeResolution", err)
		return
	}
	if replayed {
		writeJSON(w, http.StatusOK, p)
		return
	}
	writeJSON(w, http.StatusAccepted, p)
}

// ConfirmResolution is the second authorized reviewer's confirmation: the attempt takes the proposed outcome and the
// outcome event is published in the same transaction.
func (h *Handler) ConfirmResolution(w http.ResponseWriter, r *http.Request) {
	a, principalID, ok := h.reviewTarget(w, r, PaymentAttemptResolve)
	if !ok {
		return
	}
	if principalID == a.CreatedByPrincipalID {
		writeErrorCode(w, http.StatusForbidden, "segregation_of_duties", domain.ErrReviewerIsCreator.Error())
		return
	}
	updated, err := h.store.ConfirmResolution(r.Context(), a.AttemptID, chi.URLParam(r, "proposalID"), principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.writeReviewErr(w, "ConfirmResolution", err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// DeclineResolution records the reviewer's reason for not confirming; the attempt stays PENDING_UNKNOWN.
func (h *Handler) DeclineResolution(w http.ResponseWriter, r *http.Request) {
	var req domain.DeclineResolutionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" || len(req.Reason) > domain.MaxResolutionNoteLength {
		writeErrorCode(w, http.StatusBadRequest, "decline_reason_required", domain.ErrDeclineReasonRequired.Error())
		return
	}
	a, principalID, ok := h.reviewTarget(w, r, PaymentAttemptResolve)
	if !ok {
		return
	}
	if principalID == a.CreatedByPrincipalID {
		writeErrorCode(w, http.StatusForbidden, "segregation_of_duties", domain.ErrReviewerIsCreator.Error())
		return
	}
	p, err := h.store.DeclineResolution(r.Context(), a.AttemptID, chi.URLParam(r, "proposalID"), principalID, req.Reason)
	if err != nil {
		h.writeReviewErr(w, "DeclineResolution", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// ListResolutionProposals returns an attempt's proposals and their reviews.
func (h *Handler) ListResolutionProposals(w http.ResponseWriter, r *http.Request) {
	a, _, ok := h.reviewTarget(w, r, PaymentAttemptRead)
	if !ok {
		return
	}
	out, err := h.store.ListResolutionProposals(r.Context(), a.AttemptID)
	if err != nil {
		h.writeReviewErr(w, "ListResolutionProposals", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
