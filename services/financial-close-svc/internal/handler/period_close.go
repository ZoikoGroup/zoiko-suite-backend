package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Period close state machine commands (ACC-14, ZS-SVC-B-001 §17). Hard close
// and reclose live with the close's readiness and evidence logic
// (closeWithEvidence); the transitions here carry no evidence of their own
// beyond the history row every transition writes.

// StartSoftClose — POST /v1/close/periods/{id}/soft-close: OPEN →
// SOFT_CLOSE. Ordinary posting stops; close journals continue.
// PERIOD_CLOSE_INITIATE.
func (h *Handler) StartSoftClose(w http.ResponseWriter, r *http.Request) {
	if h.periodAuthority() {
		h.simpleTransition(w, r, domain.PeriodOpen, "soft-closed", "period.soft_closed", h.store.StartSoftCloseTransition, h.authoritySoftClose, nil)
		return
	}
	h.simpleTransition(w, r, domain.PeriodOpen, "soft-closed", "period.soft_closed", h.store.StartSoftCloseTransition, nil, h.mirrorSoftClose)
}

// EnterCloseReview — POST /v1/close/periods/{id}/close-review: SOFT_CLOSE →
// CLOSE_REVIEW. Only designated close journals from here; next is hard
// close. PERIOD_CLOSE_INITIATE.
func (h *Handler) EnterCloseReview(w http.ResponseWriter, r *http.Request) {
	h.simpleTransition(w, r, domain.PeriodSoftClose, "close-review-started", "period.close_review_started", h.store.EnterCloseReviewTransition, nil, nil)
}

// simpleTransition claims the caller's Idempotency-Key (SPEC_DEVIATIONS
// A11): a retry after a lost response returns the period as it now stands
// instead of 409 invalid_period_transition against a period this same key
// already moved. apply is one of the two claimed store transitions above —
// each already knows its own target state and allowed-from set.
func (h *Handler) simpleTransition(w http.ResponseWriter, r *http.Request, from, fact, legacyType string,
	apply func(ctx context.Context, id string, u domain.PeriodUpdate, fact, legacyType, correlationID, actorID, idempotencyKey, requestHash string) (*domain.FiscalPeriod, bool, error),
	pre func(ctx context.Context, tenantID, correlationID, principalID string, fp *domain.FiscalPeriod) error,
	after func(ctx context.Context, tenantID, correlationID, principalID string, fp *domain.FiscalPeriod)) {
	id := chi.URLParam(r, "id")
	idempotencyKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	var req domain.PeriodTransitionRequest
	if r.ContentLength != 0 && !decodeJSON(w, r, &req) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	fp, err := h.store.GetFiscalPeriod(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionCloseInitiate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	correlationID := correlationIDOf(r)
	// Only a transition that can happen asks the authority first; anything else falls through to
	// apply, which refuses it (or replays it) without touching REF-05.
	if pre != nil && fp.CloseStatus == from {
		if err := pre(r.Context(), tenantID, correlationID, principalID, fp); err != nil {
			writeAuthorityErr(w, err)
			return
		}
	}
	requestHash := requestFingerprint(struct {
		PeriodID string
		Req      domain.PeriodTransitionRequest
	}{id, req})
	updated, _, err := apply(r.Context(), id, domain.PeriodUpdate{
		PrincipalID: principalID, Reason: strings.TrimSpace(req.Reason), At: time.Now().UTC(),
	}, fact, legacyType, correlationID, principalID, idempotencyKey, requestHash)
	if err != nil {
		h.writeTransitionErr(w, err, updated, from)
		return
	}
	if after != nil {
		after(r.Context(), tenantID, correlationID, principalID, updated)
	}
	writeJSON(w, http.StatusOK, updated)
}

// RequestReopen — POST /v1/close/periods/{id}/reopen-requests: ask for a
// closed period to be reopened until reopen_until, with a reason. Nothing
// reopens until a different principal approves. PERIOD_REOPEN.
func (h *Handler) RequestReopen(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.RequestReopenRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", string(domain.ErrReopenReasonRequired))
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	fp, err := h.store.GetFiscalPeriod(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionPeriodReopen); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Tracker ID-01 (A11): the key is checked after authorization (a replay is still the caller's to see) and BEFORE the window is
	// judged against now, so a late retry of an accepted request returns it instead of failing validation or answering 409 pending.
	idemKey, ok := requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	idemFP := requestFingerprint(struct {
		PeriodID string                       `json:"fiscal_period_id"`
		Body     domain.RequestReopenRequest `json:"body"`
	}{id, req})
	if prior, err := h.store.ReplayReopenRequest(r.Context(), idemKey, idemFP); err != nil {
		if !writeClaimErr(w, err) {
			h.writeStoreErr(w, err, "period_not_found")
		}
		return
	} else if prior != nil {
		writeCreateResult(w, true, prior)
		return
	}
	now := time.Now().UTC()
	if !req.ReopenUntil.After(now) || req.ReopenUntil.Sub(now) > domain.MaxReopenWindow {
		writeError(w, http.StatusBadRequest, "invalid_reopen_window", string(domain.ErrReopenWindowInvalid))
		return
	}
	// While accounting-period-svc is the period authority it must also grant the reopen, and it will not
	// grant one past its own maximum window. Refusing here beats an approval that can never succeed.
	if limit := h.authorityReopenLimit(); limit > 0 && req.ReopenUntil.Sub(now) > limit {
		writeError(w, http.StatusBadRequest, "invalid_reopen_window",
			fmt.Sprintf("reopen_until must be no more than %s away while accounting-period-svc is the period authority", limit))
		return
	}
	rr := &domain.ReopenRequest{
		RequestID: uuid.NewString(), TenantID: tenantID, FiscalPeriodID: id, RequestedByPrincipalID: principalID,
		Reason: req.Reason, ReopenUntil: req.ReopenUntil.UTC(), Status: domain.ReopenPending, CreatedAt: now,
	}
	correlationID := correlationIDOf(r)
	replay, err := h.store.CreateReopenRequestClaimed(r.Context(), rr, correlationID, principalID, idemKey, idemFP)
	if err != nil {
		switch {
		case writeClaimErr(w, err):
		case errors.Is(err, domain.ErrReopenRequestPending):
			writeError(w, http.StatusConflict, "reopen_request_pending", string(domain.ErrReopenRequestPending))
		case errors.Is(err, domain.ErrInvalidPeriodTransition):
			writeError(w, http.StatusConflict, "invalid_period_transition",
				fmt.Sprintf("only a HARD_CLOSED or RECLOSED period can be reopened; this one is %s", fp.CloseStatus))
		default:
			h.writeStoreErr(w, err, "period_not_found")
		}
		return
	}
	writeCreateResult(w, replay, rr)
}

// ApproveReopen — POST /v1/close/reopen-requests/{request_id}/approve: a
// principal other than the requester reopens the period until the requested
// time. PERIOD_REOPEN_APPROVE.
func (h *Handler) ApproveReopen(w http.ResponseWriter, r *http.Request) {
	h.decideReopen(w, r, true)
}

// RejectReopen — POST /v1/close/reopen-requests/{request_id}/reject: the
// request is closed and the period stays closed. A reason is required.
// PERIOD_REOPEN_APPROVE, and not by the requester.
func (h *Handler) RejectReopen(w http.ResponseWriter, r *http.Request) {
	h.decideReopen(w, r, false)
}

func (h *Handler) decideReopen(w http.ResponseWriter, r *http.Request, approve bool) {
	requestID := chi.URLParam(r, "request_id")
	var req domain.DecideReopenRequest
	if r.ContentLength != 0 && !decodeJSON(w, r, &req) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if !approve && req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "reason is required to reject a reopen request")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	rr, err := h.store.GetReopenRequest(r.Context(), requestID)
	if errors.Is(err, domain.ErrReopenRequestNotFound) {
		writeError(w, http.StatusNotFound, "reopen_request_not_found", "")
		return
	}
	if err != nil {
		h.writeStoreErr(w, err, "reopen_request_not_found")
		return
	}
	fp, err := h.store.GetFiscalPeriod(r.Context(), rr.FiscalPeriodID)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionPeriodReopenApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Checked here for a clear answer; the store and the table enforce it too.
	if rr.RequestedByPrincipalID == principalID {
		writeError(w, http.StatusForbidden, "self_approval_forbidden", string(domain.ErrReopenSelfApproval))
		return
	}

	// A copy of the period as it was before the reopen, for the REF-05 mirror.
	periodBeforeReopen := *fp
	now := time.Now().UTC()
	correlationID := correlationIDOf(r)
	if !approve {
		decided, err := h.store.RejectReopenRequest(r.Context(), requestID, principalID, req.Reason, now, correlationID, principalID)
		if err != nil {
			h.writeReopenDecisionErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, decided)
		return
	}
	// REF-05 phase 3: the period authority authorizes the reopen before anything changes here or in the kernel.
	if h.periodAuthority() {
		why := req.Reason
		if why == "" {
			why = rr.Reason
		}
		if err := h.authorityReopen(r.Context(), tenantID, correlationID, principalID, periodBeforeReopen, why, rr.ReopenUntil); err != nil {
			h.log.Warn("period authority did not accept the reopen", zap.String("request_id", requestID), zap.Error(err))
			writeAuthorityErr(w, err)
			return
		}
	}
	// The kernel's seal is lifted first, under this request's own authority. If it cannot be, the approval does not happen: a period
	// that is reopened here but still sealed there would refuse every posting it was reopened for. If the approval then fails, the
	// seal stays lifted, which is safe: this service's own gate still refuses postings while the period is locked.
	if h.kernel != nil && h.kernelSeal {
		why := req.Reason
		if why == "" {
			why = rr.Reason
		}
		if _, err := h.kernel.ApplyKernelPeriodSeal(r.Context(), tenantID, principalID, fp.LegalEntityID, fp.PeriodName, "REOPEN", "reopen-request:"+requestID, why, "reopen-request:"+requestID); err != nil {
			h.log.Error("failed to lift the period seal in the accounting kernel", zap.String("request_id", requestID), zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "kernel_unavailable", "the period seal in the accounting kernel could not be lifted: "+err.Error())
			return
		}
	}
	decided, reopened, err := h.store.ApproveReopenRequest(r.Context(), requestID, principalID, req.Reason, now, correlationID, principalID)
	if err != nil {
		h.writeReopenDecisionErr(w, err)
		return
	}
	// period.reopened is enqueued inside ApproveReopenRequest's own
	// transaction (the transactional outbox), not published here after the
	// fact — see pg_store.go's ApplyPeriodTransition call sites.
	//
	// REF-05 phase 1: best-effort mirror (AUTHORIZE_REOPEN); off unless PERIOD_SERVICE_MIRROR=on.
	// It can never fail the approval. See period_mirror.go.
	h.mirrorReopen(r.Context(), tenantID, correlationIDOf(r), principalID, periodBeforeReopen, derefString(fp.EvidenceDocumentID), decided.Reason, rr.ReopenUntil)
	writeJSON(w, http.StatusOK, map[string]any{"reopen_request": decided, "period": reopened})
}

func (h *Handler) writeReopenDecisionErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrReopenRequestNotFound):
		writeError(w, http.StatusConflict, "reopen_request_not_pending", string(domain.ErrReopenRequestNotFound))
	case errors.Is(err, domain.ErrReopenSelfApproval):
		writeError(w, http.StatusForbidden, "self_approval_forbidden", string(domain.ErrReopenSelfApproval))
	case errors.Is(err, domain.ErrReopenWindowInvalid):
		writeError(w, http.StatusConflict, "reopen_window_passed",
			"the requested reopen window has already ended; request a new one")
	case errors.Is(err, domain.ErrInvalidPeriodTransition):
		writeError(w, http.StatusConflict, "invalid_period_transition", "the period is no longer closed")
	default:
		h.writeStoreErr(w, err, "reopen_request_not_found")
	}
}

// GetCloseHistory — GET /v1/close/periods/{id}/history: every transition
// and reopen request, oldest first. PERIOD_CLOSE_VIEW.
func (h *Handler) GetCloseHistory(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	fp, ok := h.viewablePeriod(w, r, id)
	if !ok {
		return
	}
	hist, err := h.store.GetCloseHistory(r.Context(), fp.FiscalPeriodID)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	writeJSON(w, http.StatusOK, hist)
}

// GetAvailableCloseActions — GET /v1/close/periods/{id}/available-actions:
// which close commands the period's state allows now (not whether the
// caller holds the permission for them, which authorization decides).
func (h *Handler) GetAvailableCloseActions(w http.ResponseWriter, r *http.Request) {
	fp, ok := h.viewablePeriod(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	now := time.Now().UTC()
	writeJSON(w, http.StatusOK, domain.AvailableCloseActions{
		FiscalPeriodID: fp.FiscalPeriodID, PeriodState: fp.CloseStatus, PostingPolicy: fp.PostingPolicy(now),
		Actions: availableActions(fp.CloseStatus),
	})
}

func availableActions(state string) []string {
	switch state {
	case domain.PeriodOpen:
		return []string{"soft-close"}
	case domain.PeriodSoftClose:
		return []string{"close-review"}
	case domain.PeriodCloseReview:
		return []string{"hard-close"}
	case domain.PeriodHardClosed, domain.PeriodReclosed:
		return []string{"reopen-request"}
	case domain.PeriodAuthorizedReopen:
		return []string{"reclose"}
	}
	return []string{}
}

func (h *Handler) viewablePeriod(w http.ResponseWriter, r *http.Request, id string) (*domain.FiscalPeriod, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, false
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return nil, false
	}
	fp, err := h.store.GetFiscalPeriod(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return nil, false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionCloseView); err != nil {
		h.writeAuthzErr(w, err)
		return nil, false
	}
	return fp, true
}

// writeTransitionErr answers a refused transition with the state the period
// is actually in, so a caller can tell "out of order" from "someone else
// moved it first".
func (h *Handler) writeTransitionErr(w http.ResponseWriter, err error, current *domain.FiscalPeriod, needed string) {
	if errors.Is(err, domain.ErrInvalidPeriodTransition) {
		state := "unknown"
		if current != nil {
			state = current.CloseStatus
		}
		writeError(w, http.StatusConflict, "invalid_period_transition",
			fmt.Sprintf("%s; the period is %s and this command needs %s", domain.ErrInvalidPeriodTransition, state, needed))
		return
	}
	h.writeStoreErr(w, err, "period_not_found")
}

func correlationIDOf(r *http.Request) string {
	if id := r.Header.Get("X-Correlation-ID"); id != "" {
		return id
	}
	return uuid.NewString()
}
