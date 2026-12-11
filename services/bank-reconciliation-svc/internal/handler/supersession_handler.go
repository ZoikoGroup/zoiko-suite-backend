package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-17h, CTO directive ZS-BNK05-CTO-001 D3 (owner sign-off pending). Governed supersession of a certified run.
// Off until WithGovernedSupersession is called (BANKREC_RUN_SUPERSEDE_GOVERNED); until then every route answers 404.

const (
	actionSupersedeRequest = "BANKREC_RUN_SUPERSEDE_REQUEST"
	actionSupersedeApprove = "BANKREC_RUN_SUPERSEDE_APPROVE"
)

// SupersessionStore is the store surface of the governed supersession (PgStore implements it).
type SupersessionStore interface {
	RequestSupersession(ctx context.Context, tenantID, runID, principalID, reason, correlationID string) (*domain.SupersessionRequest, error)
	DecideSupersession(ctx context.Context, tenantID, requestID, principalID string, approve bool, note, correlationID string) (*domain.SupersessionRequest, error)
	CancelSupersession(ctx context.Context, tenantID, requestID, principalID, reason, correlationID string) (*domain.SupersessionRequest, error)
	ExecuteSupersession(ctx context.Context, tenantID, requestID, principalID, periodAuthRef, correlationID string) (*domain.ExecuteSupersessionResult, error)
	GetSupersession(ctx context.Context, tenantID, requestID string) (*domain.SupersessionRequest, error)
	ListSupersessions(ctx context.Context, tenantID, runID string) ([]domain.SupersessionRequest, error)
	// GovernedSuccessorOf returns the EXECUTED request that created runID as its successor, or nil if runID is not
	// a governed successor.
	GovernedSuccessorOf(ctx context.Context, tenantID, runID string) (*domain.SupersessionRequest, error)
	// D3.4: the review requirements a supersession raised against later runs, and their independent resolution.
	ListReviewRequirements(ctx context.Context, tenantID, runID string) ([]domain.ReviewRequirement, error)
	ResolveReviewRequirement(ctx context.Context, tenantID, runID, requirementID, principalID, note string) (*domain.ReviewRequirement, error)
}

// WithGovernedSupersession turns the governed supersession routes on. authorizer may be nil: execution then fails
// closed (503), because without the close service's grant nothing may reperform a certified run's period.
func (h *Handler) WithGovernedSupersession(store SupersessionStore, authorizer domain.PeriodAuthorizer) *Handler {
	h.supersession, h.periodAuth = store, authorizer
	return h
}

func registerSupersessionRoutes(r chi.Router, h *Handler) {
	r.Post("/{run_id}/supersession-requests", h.idempotent(h.RequestSupersession))
	r.Get("/{run_id}/supersession-requests", h.ListSupersessions)
	r.Get("/{run_id}/supersession-requests/{request_id}", h.GetSupersession)
	r.Post("/{run_id}/supersession-requests/{request_id}/decision", h.idempotent(ifMatch(h.DecideSupersession)))
	r.Post("/{run_id}/supersession-requests/{request_id}/cancel", h.idempotent(ifMatch(h.CancelSupersession)))
	r.Post("/{run_id}/supersession-requests/{request_id}/execute", h.idempotent(h.ExecuteSupersession))
	r.Get("/{run_id}/review-requirements", h.ListReviewRequirements)
	r.Post("/{run_id}/review-requirements/{requirement_id}/resolve", h.idempotent(h.ResolveReviewRequirement))
}

func (h *Handler) supersessionEnabled(w http.ResponseWriter) bool {
	if h.supersession == nil {
		writeError(w, http.StatusNotFound, "governed_supersession_not_enabled", domain.ErrSupersessionDisabled.Error())
		return false
	}
	return true
}

func (h *Handler) writeSupersessionErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, domain.ErrSupersessionNotFound):
		writeError(w, http.StatusNotFound, "supersession_request_not_found", "")
	case errors.Is(err, domain.ErrRunNotFound):
		writeError(w, http.StatusNotFound, "run_not_found", "")
	case errors.Is(err, domain.ErrSupersessionFingerprintMismatch):
		writeError(w, http.StatusPreconditionFailed, "certificate_fingerprint_mismatch", err.Error())
	case errors.Is(err, domain.ErrSupersessionNotCertified):
		writeError(w, http.StatusConflict, "run_not_certified", err.Error())
	case errors.Is(err, domain.ErrSupersessionOpen):
		writeError(w, http.StatusConflict, "supersession_request_open", err.Error())
	case errors.Is(err, domain.ErrSupersessionInvalidState):
		writeError(w, http.StatusConflict, "supersession_invalid_state", err.Error())
	case errors.Is(err, domain.ErrReviewRequirementNotFound):
		writeError(w, http.StatusNotFound, "review_requirement_not_found", "")
	case errors.Is(err, domain.ErrReviewRequirementResolved):
		writeError(w, http.StatusConflict, "review_requirement_resolved", err.Error())
	case errors.Is(err, domain.ErrReviewResolverNotIndependent):
		writeError(w, http.StatusForbidden, "separation_of_duties", err.Error())
	case errors.Is(err, domain.ErrReviewNoteRequired):
		writeError(w, http.StatusBadRequest, "resolution_note_required", err.Error())
	case errors.Is(err, domain.ErrAuthorityDecisionExpired):
		writeError(w, http.StatusForbidden, "authority_decision_expired", err.Error())
	case errors.Is(err, domain.ErrUnmetObligation):
		writeError(w, http.StatusForbidden, "unmet_authorization_obligation", err.Error())
	case errors.Is(err, domain.ErrSupersessionExpired):
		writeError(w, http.StatusConflict, "supersession_approval_expired", err.Error())
	case errors.Is(err, domain.ErrSupersessionSeparationOfDuties):
		writeError(w, http.StatusForbidden, "separation_of_duties", err.Error())
	case errors.Is(err, domain.ErrPeriodAuthorizationDenied):
		writeError(w, http.StatusForbidden, "period_authorization_denied", err.Error())
	case errors.Is(err, domain.ErrPeriodAuthorizationUnavailable):
		writeError(w, http.StatusServiceUnavailable, "period_authorization_unavailable", err.Error())
	case errors.Is(err, domain.ErrRunSuperseded):
		writeError(w, http.StatusConflict, "run_superseded", err.Error())
	case errors.Is(err, domain.ErrRunInvalidTransition):
		writeError(w, http.StatusConflict, "run_invalid_transition", err.Error())
	default:
		h.writeStoreErr(w, op, err)
	}
}

// writeSupersessionAuthzErr maps an authorization failure, including an obligation this service cannot satisfy.
func (h *Handler) writeSupersessionAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrUnmetObligation) {
		writeError(w, http.StatusForbidden, "unmet_authorization_obligation", err.Error())
		return
	}
	h.writeAuthzErr(w, err)
}

// supersessionContext loads the request and its run (which must agree with the URL) and authorises the action.
func (h *Handler) supersessionContext(w http.ResponseWriter, r *http.Request, action string) (tenantID, principalID string, q *domain.SupersessionRequest, run *domain.ReconciliationRun, ok bool) {
	if tenantID, ok = h.requireTenant(w, r); !ok {
		return
	}
	if principalID, ok = h.requirePrincipal(w, r); !ok {
		return
	}
	ok = false
	var err error
	q, err = h.supersession.GetSupersession(r.Context(), tenantID, chi.URLParam(r, "request_id"))
	if err != nil {
		h.writeSupersessionErr(w, "supersession/Get", err)
		return
	}
	if q.RunID != chi.URLParam(r, "run_id") {
		writeError(w, http.StatusNotFound, "supersession_request_not_found", "")
		return
	}
	run, err = h.store.GetRun(r.Context(), tenantID, q.RunID)
	if err != nil {
		h.writeSupersessionErr(w, "supersession/GetRun", err)
		return
	}
	if action == actionRead {
		if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, action); err != nil {
			h.writeAuthzErr(w, err)
			return
		}
		return tenantID, principalID, q, run, true
	}
	// BR-17j: approve, cancel and execute are material; the PDP decision is carried to the store, which records it
	// in the append-only history. The request is re-pointed at the decision-bearing context for the store call.
	authCtx, err := h.authorizeMaterial(r.Context(), principalID, run.LegalEntityID, action)
	if err != nil {
		h.writeSupersessionAuthzErr(w, err)
		return
	}
	*r = *r.WithContext(authCtx)
	return tenantID, principalID, q, run, true
}

// POST /v1/reconciliation-runs/{run_id}/supersession-requests
func (h *Handler) RequestSupersession(w http.ResponseWriter, r *http.Request) {
	if !h.supersessionEnabled(w) {
		return
	}
	var req domain.CreateSupersessionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "reason_required", "a supersession request states why the certified run must be amended")
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeSupersessionErr(w, "RequestSupersession/GetRun", err)
		return
	}
	authCtx, err := h.authorizeMaterial(r.Context(), principalID, run.LegalEntityID, actionSupersedeRequest)
	if err != nil {
		h.writeSupersessionAuthzErr(w, err)
		return
	}
	authCtx = domain.WithSupersessionBasis(authCtx, domain.SupersessionBasis{ExpectedFingerprint: req.ExpectedCertificateFingerprint, EvidenceID: req.EvidenceID})
	q, err := h.supersession.RequestSupersession(authCtx, tenantID, runID, principalID, req.Reason, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.writeSupersessionErr(w, "RequestSupersession", err)
		return
	}
	setETag(w, q.Version)
	writeJSON(w, http.StatusCreated, q)
}

// GET /v1/reconciliation-runs/{run_id}/supersession-requests
func (h *Handler) ListSupersessions(w http.ResponseWriter, r *http.Request) {
	if !h.supersessionEnabled(w) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeSupersessionErr(w, "ListSupersessions/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.supersession.ListSupersessions(r.Context(), tenantID, runID)
	if err != nil {
		h.writeSupersessionErr(w, "ListSupersessions", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"supersession_requests": list})
}

// GET /v1/reconciliation-runs/{run_id}/supersession-requests/{request_id}
func (h *Handler) GetSupersession(w http.ResponseWriter, r *http.Request) {
	if !h.supersessionEnabled(w) {
		return
	}
	_, _, q, _, ok := h.supersessionContext(w, r, actionRead)
	if !ok {
		return
	}
	setETag(w, q.Version)
	writeJSON(w, http.StatusOK, q)
}

// POST .../supersession-requests/{request_id}/decision   {"decision":"APPROVE"|"REJECT","note":"..."}
func (h *Handler) DecideSupersession(w http.ResponseWriter, r *http.Request) {
	if !h.supersessionEnabled(w) {
		return
	}
	var req domain.DecideSupersessionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Decision != "APPROVE" && req.Decision != "REJECT" {
		writeError(w, http.StatusBadRequest, "invalid_decision", `decision must be "APPROVE" or "REJECT"`)
		return
	}
	if req.Decision == "REJECT" && req.Note == "" {
		writeError(w, http.StatusBadRequest, "note_required", "a rejection states why")
		return
	}
	tenantID, principalID, q, _, ok := h.supersessionContext(w, r, actionSupersedeApprove)
	if !ok {
		return
	}
	out, err := h.supersession.DecideSupersession(r.Context(), tenantID, q.RequestID, principalID,
		req.Decision == "APPROVE", req.Note, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.writeSupersessionErr(w, "DecideSupersession", err)
		return
	}
	setETag(w, out.Version)
	writeJSON(w, http.StatusOK, out)
}

// POST .../supersession-requests/{request_id}/cancel   {"note":"..."}
func (h *Handler) CancelSupersession(w http.ResponseWriter, r *http.Request) {
	if !h.supersessionEnabled(w) {
		return
	}
	var req struct {
		Note string `json:"note"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, principalID, q, _, ok := h.supersessionContext(w, r, actionRun)
	if !ok {
		return
	}
	out, err := h.supersession.CancelSupersession(r.Context(), tenantID, q.RequestID, principalID, req.Note, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.writeSupersessionErr(w, "CancelSupersession", err)
		return
	}
	setETag(w, out.Version)
	writeJSON(w, http.StatusOK, out)
}

// POST .../supersession-requests/{request_id}/execute   {"period_grant_id": "..."}
//
// Order: authorise the caller -> check the approval is live -> obtain the close service's single-use period grant
// (fail closed: no authorizer, an outage or a refusal stops here and nothing is written) -> supersede the run and
// create the successor in one transaction. The grant is idempotent per request, so a retry after a failure after
// this point finds the same grant rather than needing a second one.
func (h *Handler) ExecuteSupersession(w http.ResponseWriter, r *http.Request) {
	if !h.supersessionEnabled(w) {
		return
	}
	tenantID, principalID, q, run, ok := h.supersessionContext(w, r, actionRun)
	if !ok {
		return
	}
	if q.Status != domain.SupersessionApproved && q.Status != domain.SupersessionExecuted {
		h.writeSupersessionErr(w, "ExecuteSupersession", domain.ErrSupersessionInvalidState)
		return
	}
	if h.periodAuth == nil {
		h.log.Error("ExecuteSupersession: no period authorizer configured — failing closed")
		h.writeSupersessionErr(w, "ExecuteSupersession", domain.ErrPeriodAuthorizationUnavailable)
		return
	}
	// The grant is issued beforehand by the close service's period authority (never by this service) and named here.
	var body struct {
		PeriodGrantID string `json:"period_grant_id"`
	}
	if r.ContentLength != 0 && !decodeBody(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.PeriodGrantID) == "" {
		writeError(w, http.StatusBadRequest, "period_grant_id_required",
			"execution needs the period_grant_id the close service issued for this run")
		return
	}
	approvedBy := ""
	if q.DecidedBy != nil {
		approvedBy = *q.DecidedBy
	}
	grant, err := h.periodAuth.Consume(r.Context(), domain.PeriodAuthorizationScope{
		TenantID: tenantID, LegalEntityID: run.LegalEntityID, BankAccountID: run.BankAccountID,
		StatementDate: run.StatementDate, RunID: run.RunID, RequestID: q.RequestID, GrantID: strings.TrimSpace(body.PeriodGrantID),
		RequestedBy: q.RequestedBy, ApprovedBy: approvedBy,
	})
	if err != nil {
		if !errors.Is(err, domain.ErrPeriodAuthorizationDenied) {
			h.log.Error("ExecuteSupersession: period authorization failed — failing closed", zap.Error(err))
			err = domain.ErrPeriodAuthorizationUnavailable
		}
		h.writeSupersessionErr(w, "ExecuteSupersession", err)
		return
	}
	res, err := h.supersession.ExecuteSupersession(r.Context(), tenantID, q.RequestID, principalID, grant.Reference, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.writeSupersessionErr(w, "ExecuteSupersession", err)
		return
	}
	setETag(w, res.SuccessorRun.Version)
	writeJSON(w, http.StatusCreated, res)
}

// legacyLinks points a caller of the legacy completion route at its replacement (RFC 8288 relations).
const legacyLinks = `</v1/reconciliation-runs>; rel="successor-version"`

// WithLegacyCompletion sets how the legacy completion route behaves (BR-17i, CTO directive D6.2): mode is "allow",
// "guarded" or "block"; deprecatedAt, when non-zero, adds the Deprecation header (RFC 9745). No Sunset header is ever
// sent from here: that needs an agreed date.
func (h *Handler) WithLegacyCompletion(mode string, deprecatedAt time.Time) *Handler {
	h.legacyMode, h.legacyDeprecatedAt = mode, deprecatedAt
	return h
}

func (h *Handler) legacyDeprecationHeaders(w http.ResponseWriter) {
	if h.legacyDeprecatedAt.IsZero() {
		return
	}
	w.Header().Set("Deprecation", "@"+strconv.FormatInt(h.legacyDeprecatedAt.Unix(), 10))
	w.Header().Set("Link", legacyLinks)
}

// GET /v1/reconciliation-runs/{run_id}/review-requirements (D3.4): why this run needs review after a supersession.
func (h *Handler) ListReviewRequirements(w http.ResponseWriter, r *http.Request) {
	if !h.supersessionEnabled(w) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeSupersessionErr(w, "ListReviewRequirements/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.supersession.ListReviewRequirements(r.Context(), tenantID, runID)
	if err != nil {
		h.writeSupersessionErr(w, "ListReviewRequirements", err)
		return
	}
	if list == nil {
		list = []domain.ReviewRequirement{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"review_requirements": list})
}

// POST /v1/reconciliation-runs/{run_id}/review-requirements/{requirement_id}/resolve {"note": "..."} (D3.4): an
// independent principal with certification authority records that the run's certification was reviewed.
func (h *Handler) ResolveReviewRequirement(w http.ResponseWriter, r *http.Request) {
	if !h.supersessionEnabled(w) {
		return
	}
	var body struct {
		Note string `json:"note"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		h.writeSupersessionErr(w, "ResolveReviewRequirement/GetRun", err)
		return
	}
	authCtx, err := h.authorizeMaterial(r.Context(), principalID, run.LegalEntityID, actionCertify)
	if err != nil {
		h.writeSupersessionAuthzErr(w, err)
		return
	}
	req, err := h.supersession.ResolveReviewRequirement(authCtx, tenantID, runID, chi.URLParam(r, "requirement_id"), principalID, body.Note)
	if err != nil {
		h.writeSupersessionErr(w, "ResolveReviewRequirement", err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}
