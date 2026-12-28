package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligation-tracking-svc/internal/authz"
	"zoiko.io/obligation-tracking-svc/internal/containment"
	"zoiko.io/obligation-tracking-svc/internal/contracts"
	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/middleware"
	"zoiko.io/obligation-tracking-svc/internal/retention"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// headerOnBehalfOf optionally names the human subject a delegate acts for. Dispute independence is checked on it as
// well as on X-Principal-Id, so a delegate of the originator cannot review or resolve the originator's case.
const headerOnBehalfOf = "X-On-Behalf-Of"

const (
	actionObligationCreate     = "OBLIGATION_CREATE"
	actionObligationUpdate     = "OBLIGATION_UPDATE"
	actionObligationValidate   = "OBLIGATION_VALIDATE"
	actionObligationSchedule   = "OBLIGATION_SCHEDULE"
	actionObligationMarkDue    = "OBLIGATION_MARK_DUE"
	actionObligationMarkInProg = "OBLIGATION_MARK_IN_PROGRESS"
	actionObligationComplete   = "OBLIGATION_COMPLETE"
	actionObligationWaive      = "OBLIGATION_WAIVE"
	actionObligationBreach     = "OBLIGATION_RECORD_BREACH"
	actionObligationDispute    = "OBLIGATION_DISPUTE"
	actionObligationSupersede  = "OBLIGATION_SUPERSEDE"
)

// AuthZClient is the subset of authz.Client used by the handler, so tests can stub it.
type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

type Handler struct {
	store  store.Store
	authz  AuthZClient
	logger *zap.Logger

	ext       store.ExtStore
	contracts contracts.Checker
	// holds is the legal-hold check consulted on a dispute withdrawal; nil is NOT_CONFIGURED (a withdrawal then needs review, B9).
	holds           retention.Checker
	requireEvidence bool
	disputes        store.DisputeStore
	// splitActions is LEGAL_SPLIT_ACTIONS_ENFORCED (E5); false enforces the legacy actions exactly as before.
	splitActions bool

	// contain and guard are Round 2 Q13 emergency containment; a nil guard refuses contained commands (default deny).
	contain       *containment.API
	tenantContain *containment.TenantAPI
	guard         containment.Guard
}

// Events are not published from here: every store write emits its event into
// the transactional outbox in the same transaction, and the outbox relay
// (cmd/server) delivers it.
func New(st store.Store, az AuthZClient, logger *zap.Logger) *Handler {
	return &Handler{store: st, authz: az, logger: logger}
}

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	return principalID, true
}

func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, authz.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "not authorized to perform this action")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
}

// writeLifecycleErr maps a store failure to the status it deserves, shared
// by every command in this handler.
func (h *Handler) writeLifecycleErr(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.As(err, new(domain.VersionConflict)):
		var vc domain.VersionConflict
		errors.As(err, &vc)
		writeVersionConflict(w, vc)
	case errors.Is(err, domain.ErrSegregationOfDuties):
		writeCoded(w, http.StatusForbidden, "segregation_of_duties", domain.ErrSegregationOfDuties.Error())
	case errors.Is(err, domain.ErrDisputeSegregationOfDuties):
		writeCoded(w, http.StatusForbidden, "segregation_of_duties", err.Error())
	case errors.Is(err, domain.ErrDisputeWithdrawOnlyRaiser):
		writeCoded(w, http.StatusForbidden, "withdraw_requires_raiser", err.Error())
	case errors.Is(err, domain.ErrDisputeNotFound):
		writeCoded(w, http.StatusNotFound, "dispute_not_found", err.Error())
	case errors.As(err, new(domain.DisputeBlocks)):
		writeCoded(w, http.StatusConflict, "dispute_blocks_command", err.Error())
	case errors.Is(err, domain.ErrDisputeOpen):
		writeCoded(w, http.StatusConflict, "dispute_open", err.Error())
	case errors.Is(err, domain.ErrDisputeTargetClosed):
		writeCoded(w, http.StatusConflict, "obligation_closed", err.Error())
	case errors.Is(err, domain.ErrDisputeNeedsReconciliation):
		writeCoded(w, http.StatusConflict, "dispute_needs_reconciliation", err.Error())
	case errors.Is(err, domain.ErrDisputeNotReconcilable):
		writeCoded(w, http.StatusConflict, "dispute_not_reconcilable", err.Error())
	case errors.Is(err, domain.ErrDisputeOverrideExists):
		writeCoded(w, http.StatusConflict, "deadline_override_exists", err.Error())
	case errors.Is(err, domain.ErrDisputeOverrideMismatch):
		writeCoded(w, http.StatusConflict, "original_due_date_mismatch", err.Error())
	case errors.Is(err, domain.ErrDisputeResolutionScope):
		writeCoded(w, http.StatusUnprocessableEntity, "resolution_scope_outside_dispute", err.Error())
	case errors.Is(err, domain.ErrExpectedVersionRequired):
		writeCoded(w, http.StatusPreconditionRequired, "expected_version_required", err.Error())
	case errors.Is(err, domain.ErrQuarantineMakerChecker), errors.Is(err, domain.ErrQuarantineProposerNotIndependent), errors.Is(err, domain.ErrQuarantineOriginalDecider):
		writeCoded(w, http.StatusForbidden, "segregation_of_duties", err.Error())
	case errors.Is(err, domain.ErrQuarantineSuccessorConflict):
		writeCoded(w, http.StatusConflict, "quarantine_successor_conflict", err.Error())
	case errors.Is(err, domain.ErrDisputeNotQuarantined):
		writeCoded(w, http.StatusConflict, "dispute_not_quarantined", err.Error())
	case errors.Is(err, domain.ErrQuarantineReconciliationPending):
		writeCoded(w, http.StatusConflict, "quarantine_reconciliation_pending", err.Error())
	case errors.Is(err, domain.ErrQuarantineReconciliationDecided):
		writeCoded(w, http.StatusConflict, "quarantine_reconciliation_decided", err.Error())
	case errors.Is(err, domain.ErrQuarantineReconciliationNotFound):
		writeCoded(w, http.StatusNotFound, "quarantine_reconciliation_not_found", err.Error())
	case errors.Is(err, domain.ErrWithdrawalNeedsReview):
		writeCoded(w, http.StatusConflict, "withdrawal_needs_review", err.Error())
	case errors.Is(err, domain.ErrWithdrawalReviewPending):
		writeCoded(w, http.StatusConflict, "withdrawal_review_already_pending", err.Error())
	case errors.Is(err, domain.ErrWithdrawalReviewNotFound):
		writeCoded(w, http.StatusNotFound, "withdrawal_review_not_found", err.Error())
	case errors.Is(err, domain.ErrWithdrawalReviewNotPending):
		writeCoded(w, http.StatusConflict, "withdrawal_review_decided", err.Error())
	case errors.Is(err, domain.ErrWithdrawalReviewVoided):
		writeCoded(w, http.StatusConflict, "withdrawal_review_voided", err.Error())
	case errors.Is(err, domain.ErrRemedyNotOrdered):
		writeCoded(w, http.StatusUnprocessableEntity, "remedy_not_ordered", err.Error())
	case errors.Is(err, domain.ErrIdempotencyKeyReused):
		writeCoded(w, http.StatusConflict, "idempotency_key_reuse", err.Error())
	case errors.Is(err, domain.ErrIdempotencyKeyRequired):
		writeCoded(w, http.StatusBadRequest, "idempotency_key_required", err.Error())
	case errors.Is(err, domain.ErrDisputeNotDecided):
		writeCoded(w, http.StatusConflict, "dispute_not_decided", err.Error())
	case errors.Is(err, domain.ErrDisputeWrongStatus):
		writeCoded(w, http.StatusConflict, "dispute_wrong_status", err.Error())
	case errors.Is(err, domain.ErrTenantMissing):
		writeError(w, http.StatusUnauthorized, "tenant scope missing")
	case errors.Is(err, domain.ErrObligationNotFound):
		writeError(w, http.StatusNotFound, "obligation not found")
	case errors.Is(err, domain.ErrWrongStatus):
		writeError(w, http.StatusConflict, domain.ErrWrongStatus.Error())
	case errors.Is(err, domain.ErrAmbiguousDueDateBasis):
		writeError(w, http.StatusBadRequest, domain.ErrAmbiguousDueDateBasis.Error())
	case errors.Is(err, domain.ErrContractNotExecuted):
		writeCoded(w, http.StatusUnprocessableEntity, "contract_not_executed", err.Error())
	case errors.Is(err, domain.ErrEvidenceRequired):
		writeCoded(w, http.StatusUnprocessableEntity, "evidence_required", err.Error())
	case errors.As(err, new(domain.CodedFact)):
		var cf domain.CodedFact
		errors.As(err, &cf)
		writeCoded(w, http.StatusBadRequest, cf.Code, cf.Msg)
	case errors.As(err, new(domain.InvalidFact)):
		writeCoded(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, domain.ErrWaiverAuthorityRequired):
		writeError(w, http.StatusBadRequest, domain.ErrWaiverAuthorityRequired.Error())
	default:
		h.logger.Error(what, zap.Error(err))
		writeError(w, http.StatusInternalServerError, what)
	}
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/obligations", func(r chi.Router) {
		r.Post("/", h.CreateObligation)
		r.Get("/", h.ListObligations)
		r.Get("/summary", h.ObligationSummary)
		r.Get("/rollup", h.ObligationRollup)
		r.Get("/{id}", h.GetObligation)
		r.Put("/{id}", h.UpdateObligation)
		r.Post("/{id}/validate", h.ValidateExtractedObligation)
		r.Post("/{id}/schedule", h.Schedule)
		r.Post("/{id}/mark-due", h.MarkDue)
		r.Post("/{id}/mark-in-progress", h.MarkInProgress)
		r.Post("/{id}/complete", h.Complete)
		r.Post("/{id}/waive", h.Waive)
		r.Post("/{id}/record-breach", h.RecordBreach)
		r.Post("/{id}/dispute", h.Dispute)
		r.Post("/{id}/supersede", h.Supersede)
	})
	if h.ext != nil {
		registerExt(r, h)
	}
	if h.disputes != nil {
		registerDisputes(r, h)
	}
	if h.contain != nil {
		RegisterContainmentRoutes(r, h)
	}
}

func (h *Handler) CreateObligation(w http.ResponseWriter, r *http.Request) {
	tenantID := middleware.GetTenantID(r.Context())

	var req domain.CreateObligationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Title == "" || req.DueDate == "" || req.ObligationType == "" {
		writeError(w, http.StatusBadRequest, "title, due_date, and obligation_type are required")
		return
	}
	if req.ObligationType != domain.ObligationTypeContractual {
		writeError(w, http.StatusBadRequest, "obligation_type must be CONTRACTUAL — this service tracks contract-derived obligations only; statutory/regulatory/internal-policy obligations belong in obligations-svc")
		return
	}
	if req.SourceType != "" && !domain.SourceType(req.SourceType).Valid() {
		writeError(w, http.StatusBadRequest, "source_type must be CONTRACT or CLAUSE")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.CreatedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionObligationCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	o := &domain.Obligation{
		TenantID:       tenantID,
		LegalEntityID:  req.LegalEntityID,
		SourceType:     req.SourceType,
		SourceID:       req.SourceID,
		Title:          req.Title,
		Description:    req.Description,
		ObligationType: req.ObligationType,
		RiskLevel:      req.RiskLevel,
		DueDate:        req.DueDate,
		AssignedTo:     req.AssignedTo,
		ExtractedByAI:  req.ExtractedByAI,
		EffectiveFrom:  req.EffectiveFrom,
		EffectiveTo:    req.EffectiveTo,
		CreatedBy:      principalID,
	}

	if err := h.store.CreateObligation(auditCtx(r, principalID), o); err != nil {
		h.writeLifecycleErr(w, "failed to create obligation", err)
		return
	}

	writeJSON(w, http.StatusCreated, o)
}

func (h *Handler) GetObligation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// Read routes require an authenticated principal — previously unguarded.
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	o, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to get obligation", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (h *Handler) UpdateObligation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}

	var req domain.UpdateObligationRequest
	var ok bool
	if r, ok = h.bindWrite(w, r, &req); !ok {
		return
	}

	if req.Title != "" {
		existing.Title = req.Title
	}
	if req.Description != "" {
		existing.Description = req.Description
	}
	if req.ObligationType != "" {
		if req.ObligationType != domain.ObligationTypeContractual {
			writeError(w, http.StatusBadRequest, "obligation_type must be CONTRACTUAL — this service tracks contract-derived obligations only; statutory/regulatory/internal-policy obligations belong in obligations-svc")
			return
		}
		existing.ObligationType = req.ObligationType
	}
	if req.RiskLevel != "" {
		existing.RiskLevel = req.RiskLevel
	}
	if req.DueDate != "" {
		existing.DueDate = req.DueDate
	}
	if req.AssignedTo != "" {
		existing.AssignedTo = req.AssignedTo
	}
	if req.EffectiveTo != nil {
		existing.EffectiveTo = req.EffectiveTo
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.UpdatedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationUpdate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if err := h.store.UpdateObligation(auditCtx(r, principalID), existing); err != nil {
		h.writeLifecycleErr(w, "failed to update obligation", err)
		return
	}

	writeJSON(w, http.StatusOK, existing)
}

// ValidateExtractedObligation moves CANDIDATE -> PLANNED. LEG-07 §9.1: "AI
// extraction cannot activate obligation without validation" — this is that
// gate.
func (h *Handler) ValidateExtractedObligation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var ok bool
	if r, ok = h.bindWrite(w, r, nil); !ok {
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationValidate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Segregation of duties: the deciding principal may not be the one who
	// created the obligation (re-checked by the store on the locked row).
	if existing.CreatedBy != "" && existing.CreatedBy == principalID {
		writeCoded(w, http.StatusForbidden, "segregation_of_duties", domain.ErrSegregationOfDuties.Error())
		return
	}

	o, err := h.store.ValidateExtractedObligation(auditCtx(r, principalID), id, principalID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to validate obligation", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

// Schedule moves PLANNED -> ACTIVE and certifies the due date's provenance
// (source clause, trigger, calculation method — LEG-07 §9.1).
func (h *Handler) Schedule(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.ScheduleObligationRequest
	var ok bool
	if r, ok = h.bindWrite(w, r, &req); !ok {
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.ScheduledBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationSchedule); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if existing.SourceType == string(domain.SourceTypeContract) {
		req.SourceCheck = contracts.Check(r.Context(), h.contracts, middleware.GetTenantID(r.Context()), principalID, existing.SourceID)
		if req.SourceCheck == contracts.NotExecuted {
			writeCoded(w, http.StatusUnprocessableEntity, "contract_not_executed", domain.ErrContractNotExecuted.Error())
			return
		}
	}
	o, err := h.store.Schedule(auditCtx(r, principalID), id, &req)
	if err != nil {
		h.writeLifecycleErr(w, "failed to schedule obligation", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (h *Handler) MarkDue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var ok bool
	if r, ok = h.bindWrite(w, r, nil); !ok {
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationMarkDue); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	o, err := h.store.MarkDue(auditCtx(r, principalID), id, principalID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to mark obligation due", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (h *Handler) MarkInProgress(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var ok bool
	if r, ok = h.bindWrite(w, r, nil); !ok {
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationMarkInProg); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	o, err := h.store.MarkInProgress(auditCtx(r, principalID), id, principalID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to mark obligation in progress", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (h *Handler) Complete(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var ok bool
	if r, ok = h.bindWrite(w, r, nil); !ok {
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationComplete); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if h.requireEvidence && h.ext != nil {
		n, err := h.ext.CountEvidence(r.Context(), id, domain.EvidenceCompletion)
		if err != nil {
			h.writeLifecycleErr(w, "failed to check completion evidence", err)
			return
		}
		if n == 0 {
			writeCoded(w, http.StatusUnprocessableEntity, "evidence_required", domain.ErrEvidenceRequired.Error())
			return
		}
	}
	o, err := h.store.Complete(auditCtx(r, principalID), id, principalID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to complete obligation", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

// Waive is distinct from satisfaction and requires documented authority
// (LEG-07 §9.1).
func (h *Handler) Waive(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.WaiveObligationRequest
	var ok bool
	if r, ok = h.bindWrite(w, r, &req); !ok {
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.WaivedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationWaive); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// Segregation of duties: the deciding principal may not be the one who
	// created the obligation (re-checked by the store on the locked row).
	if existing.CreatedBy != "" && existing.CreatedBy == principalID {
		writeCoded(w, http.StatusForbidden, "segregation_of_duties", domain.ErrSegregationOfDuties.Error())
		return
	}

	o, err := h.store.Waive(auditCtx(r, principalID), id, &req)
	if err != nil {
		h.writeLifecycleErr(w, "failed to waive obligation", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

// RecordBreach records the fact of breach only — LEG-07 §9.1: no automatic
// financial accrual, payment or legal remedy.
func (h *Handler) RecordBreach(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.RecordBreachRequest
	var ok bool
	if r, ok = h.bindWrite(w, r, &req); !ok {
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.BreachedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationBreach); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	o, err := h.store.RecordBreach(auditCtx(r, principalID), id, &req)
	if err != nil {
		h.writeLifecycleErr(w, "failed to record breach", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (h *Handler) Dispute(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.DisputeObligationRequest
	var ok bool
	if r, ok = h.bindWrite(w, r, &req); !ok {
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.DisputedBy) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationDispute); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	o, err := h.store.Dispute(auditCtx(r, principalID), id, &req)
	if err != nil {
		h.writeLifecycleErr(w, "failed to dispute obligation", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func (h *Handler) Supersede(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req domain.SupersedeObligationRequest
	var ok bool
	if r, ok = h.bindWrite(w, r, &req); !ok {
		return
	}
	if req.SupersededBy == "" {
		writeError(w, http.StatusBadRequest, "superseded_by is required")
		return
	}

	existing, err := h.store.GetObligation(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch obligation", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionObligationSupersede); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	o, err := h.store.Supersede(auditCtx(r, principalID), id, req.SupersededBy)
	if err != nil {
		h.writeLifecycleErr(w, "failed to supersede obligation", err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// requireActor applies the platform actor rule to a request-body actor field
// (created_by, updated_by, …): the actor of a write is the authenticated
// X-Principal-Id. An absent body value is filled from the principal by the
// caller; a present value naming someone else is refused 403 actor_mismatch
// rather than silently recorded or silently overridden.
func requireActor(w http.ResponseWriter, principalID, bodyActor string) bool {
	if bodyActor != "" && bodyActor != principalID {
		writeCoded(w, http.StatusForbidden, "actor_mismatch", "request body actor does not match the authenticated principal")
		return false
	}
	return true
}

// auditCtx attaches the write attribution (principal + correlation id) that
// the store stamps on the outbox event it writes in the same transaction.
func auditCtx(r *http.Request, principalID string) context.Context {
	return store.WithAudit(r.Context(), store.Audit{ActorID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID"),
		SubjectID: strings.TrimSpace(r.Header.Get(headerOnBehalfOf))})
}

// writeCoded is writeError plus a stable machine-readable code.
func writeCoded(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}
