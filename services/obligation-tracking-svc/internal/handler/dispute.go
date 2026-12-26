package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligation-tracking-svc/internal/containment"
	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/retention"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// Permission actions the dispute path asks the authorization service about, per legal entity.
const (
	actionDisputeRaise    = "OBLIGATION_DISPUTE_RAISE"
	actionDisputeReview   = "OBLIGATION_DISPUTE_REVIEW"
	actionDisputeEscalate = "OBLIGATION_DISPUTE_ESCALATE"
	actionDisputeResolve  = "OBLIGATION_DISPUTE_RESOLVE"
	actionDisputeWithdraw = "OBLIGATION_DISPUTE_WITHDRAW"
	// A correction of a finalised decision is its own protected command: a successor decision. It is deliberately not
	// the resolve action, so the right to decide a case is not the right to rewrite a decision (migration 000090).
	actionDisputeSuccessor = "OBLIGATION_DISPUTE_SUCCESSOR_RECORD"
	// PROPOSED (directive 083, registered by access-control-svc): the controlled expedited escalation of an urgent lawful case (D4)
	// and the recording of a remedy fulfilment (D5). Neither reuses an existing action: they are not the right to review or resolve.
	actionDisputeEscalateUrgent = "OBLIGATION_DISPUTE_ESCALATE_URGENT"
	actionDisputeRemedyFulfil   = "OBLIGATION_DISPUTE_REMEDY_FULFIL"
	// The deadline override is a resolution-level decision and the reconciliation a review-level one; both reuse the
	// existing actions rather than adding new ones.
	actionDisputeDeadlineOverride = actionDisputeResolve
	actionDisputeReconcile        = actionDisputeReview
)

// WithDisputes enables the dispute resolution routes.
func (h *Handler) WithDisputes(d store.DisputeStore) *Handler { h.disputes = d; return h }

func registerDisputes(r chi.Router, h *Handler) {
	r.Post("/v1/obligations/{id}/disputes", h.RaiseDispute)
	r.Get("/v1/obligations/{id}/disputes", h.ListDisputes)
	r.Get("/v1/obligation-disputes/{dispute_id}", h.GetDispute)
	r.Post("/v1/obligation-disputes/{dispute_id}/start-review", h.StartDisputeReview)
	r.Post("/v1/obligation-disputes/{dispute_id}/escalate", h.EscalateDispute)
	r.Post("/v1/obligation-disputes/{dispute_id}/escalate-urgent", h.EscalateDisputeUrgent)
	r.Post("/v1/obligation-disputes/{dispute_id}/resolve", h.ResolveDispute)
	r.Post("/v1/obligation-disputes/{dispute_id}/withdraw", h.WithdrawDispute)
	r.Post("/v1/obligation-disputes/{dispute_id}/withdrawal-reviews/{review_id}/approve", h.ApproveWithdrawalReview)
	r.Post("/v1/obligation-disputes/{dispute_id}/withdrawal-reviews/{review_id}/decline", h.DeclineWithdrawalReview)
	r.Post("/v1/obligation-disputes/{dispute_id}/remedy-fulfilments", h.RecordRemedyFulfilment)
	r.Post("/v1/obligation-disputes/{dispute_id}/deadline-override", h.RecordDeadlineOverride)
	r.Post("/v1/obligation-disputes/{dispute_id}/reconcile", h.ReconcileDispute)
	r.Post("/v1/obligation-disputes/{dispute_id}/successor-decisions", h.RecordSuccessorDecision)
	registerQuarantine(r, h)
}

// bindDisputeWrite decodes the body into req and attaches the optional expected_version / X-Expected-Version to the
// dispute (not the obligation): the store checks it under the dispute's row lock.
func bindDisputeWrite(w http.ResponseWriter, r *http.Request, req any) (*http.Request, bool) {
	probe, ok := (&Handler{}).bindWrite(w, r, req)
	if !ok {
		return r, false
	}
	// bindWrite attached the version to the obligation key; re-attach it to the dispute key instead.
	ctx := r.Context()
	// The other aggregate the command touches: optional X-Expected-Obligation-Version.
	if hv := strings.TrimSpace(r.Header.Get("X-Expected-Obligation-Version")); hv != "" {
		n, err := strconv.ParseInt(hv, 10, 64)
		if err != nil || n < 1 {
			writeCoded(w, http.StatusBadRequest, "invalid_expected_version", "X-Expected-Obligation-Version must be an integer >= 1")
			return r, false
		}
		ctx = store.WithExpectedObligationVersion(ctx, n)
	}
	v, present := store.ExpectedVersionFrom(probe.Context())
	if present {
		ctx = store.WithExpectedDisputeVersion(ctx, v)
	}
	return r.WithContext(ctx), true
}

// RaiseDispute serves POST /v1/obligations/{id}/disputes. expected_version, when sent, is the obligation's.
func (h *Handler) RaiseDispute(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.RaiseDisputeRequest
	var ok bool
	if r, ok = h.bindWrite(w, r, &req); !ok {
		return
	}
	if err := req.Validate(); err != nil {
		h.writeLifecycleErr(w, "invalid dispute", err)
		return
	}
	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok || !requireActor(w, principalID, req.RaisedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionDisputeRaise); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	d, err := h.disputes.RaiseDispute(auditCtx(r, principalID), id, req)
	if err != nil {
		h.writeLifecycleErr(w, "failed to raise dispute", err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

func (h *Handler) ListDisputes(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	out, err := h.disputes.ListDisputes(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to list disputes", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"disputes": out, "count": len(out)})
}

func (h *Handler) GetDispute(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	out, err := h.disputes.GetDispute(r.Context(), chi.URLParam(r, "dispute_id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to read dispute", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// disputeCommand is the shared shape of the four dispute transitions: bind, validate, look the dispute up for its
// legal entity, authorize, (when class is set) consult the Q13 containment switch, then run the store command.
func (h *Handler) disputeCommand(w http.ResponseWriter, r *http.Request, req any, bodyActor func() string, validate func() error, action string, class containment.CommandClass,
	run func(ctx *http.Request, principalID, id string) (*domain.Dispute, error)) {
	h.disputeCommandResp(w, r, req, bodyActor, validate, action, class,
		func(r *http.Request, p, id string) (any, int, error) {
			d, err := run(r, p, id)
			return d, http.StatusOK, err
		})
}

// disputeCommandResp is disputeCommand where the command chooses the response body and status (for example 202 when a
// withdrawal is queued for review).
func (h *Handler) disputeCommandResp(w http.ResponseWriter, r *http.Request, req any, bodyActor func() string, validate func() error, action string, class containment.CommandClass,
	run func(ctx *http.Request, principalID, id string) (any, int, error)) {
	id := chi.URLParam(r, "dispute_id")
	var ok bool
	if r, ok = bindDisputeWrite(w, r, req); !ok {
		return
	}
	if validate != nil {
		if err := validate(); err != nil {
			h.writeLifecycleErr(w, "invalid dispute command", err)
			return
		}
	}
	existing, err := h.disputes.GetDispute(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch dispute", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok || !requireActor(w, principalID, bodyActor()) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if class != "" && h.contained(w, r, existing.LegalEntityID, class) {
		return
	}
	out, status, err := run(r, principalID, id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to update dispute", err)
		return
	}
	writeJSON(w, status, out)
}

func (h *Handler) StartDisputeReview(w http.ResponseWriter, r *http.Request) {
	var req domain.StartDisputeReviewRequest
	h.disputeCommand(w, r, &req, func() string { return req.ReviewedBy }, nil, actionDisputeReview, "",
		func(r *http.Request, p, id string) (*domain.Dispute, error) {
			return h.disputes.StartDisputeReview(auditCtx(r, p), id, req)
		})
}

func (h *Handler) EscalateDispute(w http.ResponseWriter, r *http.Request) {
	var req domain.EscalateDisputeRequest
	h.disputeCommand(w, r, &req, func() string { return req.EscalatedBy }, func() error { return req.Validate() }, actionDisputeEscalate, "",
		func(r *http.Request, p, id string) (*domain.Dispute, error) {
			return h.disputes.EscalateDispute(auditCtx(r, p), id, req)
		})
}

func (h *Handler) ResolveDispute(w http.ResponseWriter, r *http.Request) {
	var req domain.ResolveDisputeRequest
	h.disputeCommand(w, r, &req, func() string { return req.ResolvedBy }, func() error { return req.Validate() }, actionDisputeResolve, containment.ClassDisputeFinalization,
		func(r *http.Request, p, id string) (*domain.Dispute, error) {
			return h.disputes.ResolveDispute(auditCtx(r, p), id, req)
		})
}

// holdCheck asks the hold authority about the dispute's legal entity. A case that cannot be read is UNAVAILABLE.
func (h *Handler) holdCheck(r *http.Request, principalID, disputeID string) string {
	cur, err := h.disputes.GetDispute(r.Context(), disputeID)
	if err != nil {
		return domain.HoldCheckUnavailable
	}
	return retention.Check(r.Context(), h.holds, r.Header.Get("X-Tenant-Id"), principalID, r.Header.Get("X-Correlation-ID"), cur.LegalEntityID)
}

// WithdrawDispute serves POST .../withdraw (directive 083 B9). A hold (HELD) is recorded and does not bar the withdrawal.
// When the hold source is UNAVAILABLE or NOT_CONFIGURED the withdrawal does not complete: it is queued as a withdrawal
// review (202 withdrawal_review_pending) that a different authorised person approves or declines; the dispute stays open.
// Withdrawal remains ungated by containment (D12: lawful mitigation).
func (h *Handler) WithdrawDispute(w http.ResponseWriter, r *http.Request) {
	var req domain.WithdrawDisputeRequest
	h.disputeCommandResp(w, r, &req, func() string { return req.WithdrawnBy }, func() error { return req.Validate() }, actionDisputeWithdraw, "",
		func(r *http.Request, p, id string) (any, int, error) {
			req.LegalHoldCheck = h.holdCheck(r, p, id)
			d, err := h.disputes.WithdrawDispute(auditCtx(r, p), id, req)
			if errors.Is(err, domain.ErrWithdrawalNeedsReview) {
				rv, cur, err := h.disputes.RequestWithdrawalReview(auditCtx(r, p), id, req)
				if err != nil {
					return nil, 0, err
				}
				return map[string]any{"code": "withdrawal_review_pending", "withdrawal_review": rv, "dispute": cur,
					"message": "the legal hold source did not answer (" + rv.HoldCheckAtRequest + "): the withdrawal is queued for review by a different authorised person; the dispute stays open"}, http.StatusAccepted, nil
			}
			return d, http.StatusOK, err
		})
}

func (h *Handler) decideWithdrawalReview(w http.ResponseWriter, r *http.Request, approve bool) {
	reviewID := chi.URLParam(r, "review_id")
	var req domain.DecideWithdrawalReviewRequest
	h.disputeCommandResp(w, r, &req, func() string { return req.DecidedBy }, func() error { return req.Validate() }, actionDisputeWithdraw, "",
		func(r *http.Request, p, id string) (any, int, error) {
			req.HoldCheck = h.holdCheck(r, p, id)
			decide := h.disputes.DeclineWithdrawalReview
			if approve {
				decide = h.disputes.ApproveWithdrawalReview
			}
			rv, d, err := decide(auditCtx(r, p), id, reviewID, req)
			if err != nil {
				return nil, 0, err
			}
			return map[string]any{"withdrawal_review": rv, "dispute": d}, http.StatusOK, nil
		})
}

// ApproveWithdrawalReview serves POST .../withdrawal-reviews/{review_id}/approve: a different authorised person completes
// the queued withdrawal. It needs the same action as a withdrawal and is refused for the person who raised the case.
func (h *Handler) ApproveWithdrawalReview(w http.ResponseWriter, r *http.Request) {
	h.decideWithdrawalReview(w, r, true)
}

// DeclineWithdrawalReview serves POST .../withdrawal-reviews/{review_id}/decline: the dispute stays open and unchanged.
func (h *Handler) DeclineWithdrawalReview(w http.ResponseWriter, r *http.Request) {
	h.decideWithdrawalReview(w, r, false)
}

// EscalateDisputeUrgent serves POST .../escalate-urgent (D4): the controlled expedited route OPEN -> ESCALATED for an urgent
// lawful case. It needs its own action, a mandatory reason and an actor independent of the case's raiser, and never changes
// the obligation or its due date. The ordinary OPEN -> IN_REVIEW -> ESCALATED flow (POST .../escalate) is unchanged.
func (h *Handler) EscalateDisputeUrgent(w http.ResponseWriter, r *http.Request) {
	var req domain.UrgentEscalateDisputeRequest
	h.disputeCommand(w, r, &req, func() string { return req.EscalatedBy }, func() error { return req.Validate() }, actionDisputeEscalateUrgent, "",
		func(r *http.Request, p, id string) (*domain.Dispute, error) {
			return h.disputes.EscalateDisputeUrgent(auditCtx(r, p), id, req)
		})
}

// RecordRemedyFulfilment serves POST .../remedy-fulfilments (D5): it records that a remedy the decision ordered was carried
// out. It needs an Idempotency-Key, expected_version (the case row_version) and an evidence reference; the evidence is
// UNVERIFIED. It returns 201 (200 on an idempotent replay) and changes nothing on the case, the obligation or any clock.
func (h *Handler) RecordRemedyFulfilment(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "dispute_id")
	var req domain.RecordRemedyFulfilmentRequest
	var ok bool
	if r, ok = bindDisputeWrite(w, r, &req); !ok {
		return
	}
	req.IdempotencyKey = r.Header.Get("Idempotency-Key")
	if err := req.Validate(); err != nil {
		if errors.Is(err, domain.ErrIdempotencyKeyRequired) {
			writeCoded(w, http.StatusBadRequest, "idempotency_key_required", err.Error())
			return
		}
		h.writeLifecycleErr(w, "invalid remedy fulfilment", err)
		return
	}
	existing, err := h.disputes.GetDispute(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch dispute", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok || !requireActor(w, principalID, req.RecordedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionDisputeRemedyFulfil); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	f, replay, err := h.disputes.RecordRemedyFulfilment(auditCtx(r, principalID), id, req)
	if err != nil {
		h.writeLifecycleErr(w, "failed to record remedy fulfilment", err)
		return
	}
	status := http.StatusCreated
	if replay {
		status = http.StatusOK
	}
	writeJSON(w, status, f)
}

// RecordDeadlineOverride serves POST /v1/obligation-disputes/{dispute_id}/deadline-override.
func (h *Handler) RecordDeadlineOverride(w http.ResponseWriter, r *http.Request) {
	var req domain.DeadlineOverrideRequest
	h.disputeCommand(w, r, &req, func() string { return req.OverriddenBy }, func() error { return req.Validate() }, actionDisputeDeadlineOverride, "",
		func(r *http.Request, p, id string) (*domain.Dispute, error) {
			return h.disputes.RecordDeadlineOverride(auditCtx(r, p), id, req)
		})
}

// RecordSuccessorDecision serves POST /v1/obligation-disputes/{dispute_id}/successor-decisions: a versioned correction of
// a finalised decision. It returns 201 with the new decision version; the case and the obligation are not changed.
func (h *Handler) RecordSuccessorDecision(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "dispute_id")
	var req domain.SuccessorDecisionRequest
	var ok bool
	if r, ok = bindDisputeWrite(w, r, &req); !ok {
		return
	}
	if err := req.Validate(); err != nil {
		h.writeLifecycleErr(w, "invalid dispute command", err)
		return
	}
	existing, err := h.disputes.GetDispute(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch dispute", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok || !requireActor(w, principalID, req.DecidedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionDisputeSuccessor); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if h.contained(w, r, existing.LegalEntityID, containment.ClassDisputeFinalization) {
		return
	}
	sd, err := h.disputes.RecordSuccessorDecision(auditCtx(r, principalID), id, req)
	if err != nil {
		h.writeLifecycleErr(w, "failed to record successor decision", err)
		return
	}
	writeJSON(w, http.StatusCreated, sd)
}

// ReconcileDispute serves POST /v1/obligation-disputes/{dispute_id}/reconcile.
func (h *Handler) ReconcileDispute(w http.ResponseWriter, r *http.Request) {
	var req domain.ReconcileDisputeRequest
	h.disputeCommand(w, r, &req, func() string { return req.ReconciledBy }, func() error { return req.Validate() }, actionDisputeReconcile, "",
		func(r *http.Request, p, id string) (*domain.Dispute, error) {
			return h.disputes.ReconcileDispute(auditCtx(r, p), id, req)
		})
}
