package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/authz"
	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/jurisdictions"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// Action types passed to authorization-svc for each write action this
// service performs. No domain service self-authorizes a material action.
const (
	ActionFilingRequirementCreate = "FILING_REQUIREMENT_CREATE"
	ActionFilingRequirementUpdate = "FILING_REQUIREMENT_UPDATE"
	ActionFilingSubmit            = "FILING_SUBMIT"
	ActionFilingConfirm           = "FILING_CONFIRM"
	ActionFilingMarkOverdue       = "FILING_MARK_OVERDUE"
	// ActionFilingReject records that the authority rejected a submission.
	ActionFilingReject = "FILING_REJECT"
	// ActionFilingRequirementRead guards GET /requirements and
	// GET /requirements/{id} (reads used to be served to any caller in the
	// tenant without an authorization decision).
	ActionFilingRequirementRead = "FILING_REQUIREMENT_READ"
)

// Stable error codes for refusals added by the read-authorization, actor
// and segregation-of-duties rules.
const (
	codeActorMismatch       = "actor_mismatch"
	codeSegregationOfDuties = "segregation_of_duties"
	codeFilingTypeUnknown   = "filing_type_not_configured"
)

// AuthzClient is the authorization-svc contract this handler depends on.
// Defined here (rather than depending on the concrete *authz.Client) so
// tests can supply a stub.
type AuthzClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// Handler serves the filing-tracker API. Events are not published from here:
// every write emits its event through the store's transactional outbox,
// delivered by internal/outbox.Relay.
type Handler struct {
	store  store.Store
	authz  AuthzClient
	logger *zap.Logger
	// filingTypes, when non-empty, is the configured set of filing types a
	// requirement may name (FILING_TYPES). Which returns an authority expects
	// is country configuration, never decided here; empty accepts any type.
	filingTypes map[string]bool
	today       func() string
	// contain and containGuard are Round 2 Q13 emergency containment; a nil guard refuses contained commands (default deny).
	contain      *containment.API
	tenantContain *containment.TenantAPI
	containGuard containment.Guard
	// jurisdictions answers jurisdiction code checks; nil leaves codes NOT_CHECKED.
	jurisdictions jurisdictions.Checker
}

func New(st store.Store, az AuthzClient, logger *zap.Logger) *Handler {
	return &Handler{store: st, authz: az, logger: logger, today: func() string { return time.Now().UTC().Format("2006-01-02") }}
}

// WithFilingTypes restricts the filing types a requirement may name.
func (h *Handler) WithFilingTypes(types []string) *Handler {
	h.filingTypes = map[string]bool{}
	for _, t := range types {
		if t = strings.TrimSpace(t); t != "" {
			h.filingTypes[t] = true
		}
	}
	return h
}

var sourceTypePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,39}$`)

const maxRefLen = 200

// flagged sets the derived overdue flag for today.
func (h *Handler) flagged(f *domain.FilingRequirement) *domain.FilingRequirement {
	f.FlagOverdue(h.today())
	return f
}

// eventMeta is the identity recorded on the outbox event of a write.
func eventMeta(r *http.Request, principalID string) store.EventMeta {
	return store.EventMeta{ActorID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID")}
}

// resolveActor applies the platform actor rule to a body-supplied actor
// field: the actor of a write is the gateway-verified X-Principal-Id. An
// absent field is filled from the principal; a different value is refused
// 403 actor_mismatch. Returns the actor to store.
func resolveActor(w http.ResponseWriter, field, claimed, principalID string) (string, bool) {
	if claimed != "" && claimed != principalID {
		writeCoded(w, http.StatusForbidden, codeActorMismatch, field+" must be the authenticated principal (X-Principal-Id)")
		return "", false
	}
	return principalID, true
}

// authorizeRead requires a principal (401) holding FILING_REQUIREMENT_READ
// for scope (403 on deny, 503 when authorization-svc is unreachable).
// Pattern: purchase-request-svc authorizeRead.
func (h *Handler) authorizeRead(w http.ResponseWriter, r *http.Request, scope string) bool {
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return false
	}
	return h.checkAllowed(w, r, principalID, scope, ActionFilingRequirementRead)
}

// requirePrincipal extracts the caller's principal from the X-Principal-Id
// header. If missing, it writes a 401 and returns ok=false.
func requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	return principalID, true
}

// checkAllowed calls authorization-svc and writes the appropriate error
// response (403 for an explicit denial, 503 for anything else, including
// unavailability) if the action is not granted. Fails CLOSED.
func (h *Handler) checkAllowed(w http.ResponseWriter, r *http.Request, principalID, legalEntityID, actionType string) bool {
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionType); err != nil {
		if errors.Is(err, authz.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "not authorized to perform this action")
			return false
		}
		writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
		return false
	}
	return true
}

func RegisterRoutes(r chi.Router, h *Handler) {
	containment.Routes(r, h.contain)
	containment.TenantRoutes(r, h.tenantContain)
	r.Route("/v1/filing-tracker/requirements", func(r chi.Router) {
		r.Post("/", h.Create)
		r.Get("/", h.List)
		r.Get("/{id}", h.GetByID)
		r.Put("/{id}", withExpectedVersion(h.Update))
		r.Post("/{id}/submit", withExpectedVersion(h.Submit))
		r.Post("/{id}/confirm", withExpectedVersion(h.Confirm))
		r.Post("/{id}/reject", withExpectedVersion(h.Reject))
		r.Post("/{id}/mark-overdue", withExpectedVersion(h.MarkOverdue))
	})
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	tenantID := middleware.GetTenantID(r.Context())

	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}

	var req domain.CreateRequirementRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.LegalEntityID == "" || req.JurisdictionID == "" || req.FilingAuthority == "" || req.DueDate == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id, jurisdiction_id, filing_authority, and due_date are required")
		return
	}
	if _, err := time.Parse("2006-01-02", req.DueDate); err != nil {
		writeError(w, http.StatusBadRequest, "due_date must be a date (YYYY-MM-DD)")
		return
	}
	req.SourceType, req.SourceRef, req.FilingType = strings.TrimSpace(req.SourceType), strings.TrimSpace(req.SourceRef), strings.TrimSpace(req.FilingType)
	if (req.SourceType == "") != (req.SourceRef == "") {
		writeError(w, http.StatusBadRequest, "source_type and source_ref are given together or not at all")
		return
	}
	if req.SourceType != "" {
		if !sourceTypePattern.MatchString(req.SourceType) || len(req.SourceRef) > maxRefLen {
			writeError(w, http.StatusBadRequest, "source_type must be an upper-case code and source_ref at most 200 characters")
			return
		}
		// A filing that reports on a business object names its return type;
		// the legacy VAT default applies only to unlinked requirements.
		if req.FilingType == "" {
			writeError(w, http.StatusBadRequest, "filing_type is required when a source is named")
			return
		}
	}
	if len(h.filingTypes) > 0 && req.FilingType != "" && !h.filingTypes[req.FilingType] {
		writeCoded(w, http.StatusUnprocessableEntity, codeFilingTypeUnknown, "filing_type "+req.FilingType+" is not in this deployment's configured filing types")
		return
	}

	if !h.checkAllowed(w, r, principalID, req.LegalEntityID, ActionFilingRequirementCreate) {
		return
	}
	createdBy, ok := resolveActor(w, "created_by", req.CreatedBy, principalID)
	if !ok {
		return
	}

	f := &domain.FilingRequirement{
		TenantID:        tenantID,
		LegalEntityID:   req.LegalEntityID,
		JurisdictionID:  req.JurisdictionID,
		FilingAuthority: req.FilingAuthority,
		FilingType:      req.FilingType,
		PeriodKey:       req.PeriodKey,
		DueDate:         req.DueDate,
		Notes:           req.Notes,
		CreatedBy:       createdBy,
		SourceType:      nonEmpty(req.SourceType),
		SourceRef:       nonEmpty(req.SourceRef),
	}

	if err := h.store.Create(r.Context(), f, eventMeta(r, principalID)); err != nil {
		if errors.Is(err, domain.ErrDuplicateRequirement) {
			writeError(w, http.StatusConflict, domain.ErrDuplicateRequirement.Error())
			return
		}
		h.logger.Error("create filing requirement failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to create filing requirement")
		return
	}
	writeJSON(w, http.StatusCreated, h.flagged(f))
}

func (h *Handler) GetByID(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, ok := requirePrincipal(w, r); !ok {
		return
	}
	f, err := h.store.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrRequirementNotFound) {
			writeError(w, http.StatusNotFound, "filing requirement not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get filing requirement")
		return
	}
	if !h.authorizeRead(w, r, f.LegalEntityID) {
		return
	}
	writeJSON(w, http.StatusOK, h.flagged(f))
}

func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := domain.ListFilter{
		LegalEntityID:   q.Get("legal_entity_id"),
		JurisdictionID:  q.Get("jurisdiction_id"),
		FilingAuthority: q.Get("filing_authority"),
		Status:          q.Get("status"),
		SourceType:      q.Get("source_type"),
		SourceRef:       q.Get("source_ref"),
	}
	legalEntityID := filter.LegalEntityID

	// Authorized against the requested legal entity, or the tenant when the
	// list spans entities (purchase-request-svc ListRequests).
	scope := legalEntityID
	if scope == "" {
		scope = middleware.GetTenantID(r.Context())
	}
	if !h.authorizeRead(w, r, scope) {
		return
	}

	requirements, err := h.store.List(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list filing requirements")
		return
	}
	if requirements == nil {
		requirements = []domain.FilingRequirement{}
	}
	for i := range requirements {
		h.flagged(&requirements[i])
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"filing_requirements": requirements,
		"total":               len(requirements),
	})
}

func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}

	existing, err := h.store.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrRequirementNotFound) {
			writeError(w, http.StatusNotFound, "filing requirement not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch filing requirement")
		return
	}

	if !h.checkAllowed(w, r, principalID, existing.LegalEntityID, ActionFilingRequirementUpdate) {
		return
	}

	var req domain.CreateRequirementRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.Notes != "" {
		existing.Notes = req.Notes
	}

	if err := h.store.Update(r.Context(), existing, eventMeta(r, principalID)); err != nil {
		if writeVersionConflict(w, err) {
			return
		}
		if errors.Is(err, domain.ErrRequirementNotFound) {
			writeError(w, http.StatusNotFound, "filing requirement not found")
			return
		}
		h.logger.Error("update filing requirement failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to update filing requirement")
		return
	}
	writeJSON(w, http.StatusOK, h.flagged(existing))
}

func (h *Handler) Submit(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}

	existing, err := h.store.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrRequirementNotFound) {
			writeError(w, http.StatusNotFound, "filing requirement not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch filing requirement")
		return
	}

	var req domain.SubmitFilingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// submitted_by is no longer required in the body: the submitter is the
	// authenticated principal (a differing value is refused below).
	req.SubmissionReference, req.EvidenceRef = strings.TrimSpace(req.SubmissionReference), strings.TrimSpace(req.EvidenceRef)
	if req.SubmissionReference == "" {
		writeError(w, http.StatusBadRequest, "submission_reference is required")
		return
	}
	if len(req.SubmissionReference) > maxRefLen || len(req.EvidenceRef) > maxRefLen {
		writeError(w, http.StatusBadRequest, "submission_reference and evidence_ref are at most 200 characters")
		return
	}

	if !h.checkAllowed(w, r, principalID, existing.LegalEntityID, ActionFilingSubmit) {
		return
	}
	submittedBy, ok := resolveActor(w, "submitted_by", req.SubmittedBy, principalID)
	if !ok {
		return
	}
	req.SubmittedBy = submittedBy

	f, err := h.store.Submit(r.Context(), id, &req, eventMeta(r, principalID))
	if err != nil {
		switch {
		case writeVersionConflict(w, err):
		case errors.Is(err, domain.ErrRequirementNotFound):
			writeError(w, http.StatusNotFound, "filing requirement not found")
		case errors.Is(err, domain.ErrAlreadySubmitted):
			writeError(w, http.StatusConflict, "filing requirement is already submitted")
		default:
			h.logger.Error("submit filing requirement failed", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "failed to submit filing requirement")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.flagged(f))
}

func (h *Handler) Confirm(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}

	existing, err := h.store.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrRequirementNotFound) {
			writeError(w, http.StatusNotFound, "filing requirement not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch filing requirement")
		return
	}

	var req domain.ConfirmFilingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.ConfirmationReference, req.EvidenceRef = strings.TrimSpace(req.ConfirmationReference), strings.TrimSpace(req.EvidenceRef)
	if req.ConfirmationReference == "" {
		writeError(w, http.StatusBadRequest, "confirmation_reference is required")
		return
	}
	if len(req.ConfirmationReference) > maxRefLen || len(req.EvidenceRef) > maxRefLen {
		writeError(w, http.StatusBadRequest, "confirmation_reference and evidence_ref are at most 200 characters")
		return
	}

	if !h.checkAllowed(w, r, principalID, existing.LegalEntityID, ActionFilingConfirm) {
		return
	}
	// Segregation of duties: the submitter may not confirm their own filing.
	// Re-checked by the store under the row lock.
	if existing.SubmittedBy != nil && *existing.SubmittedBy == principalID {
		writeCoded(w, http.StatusForbidden, codeSegregationOfDuties, domain.ErrSegregationOfDuties.Error())
		return
	}

	f, err := h.store.Confirm(r.Context(), id, &req, eventMeta(r, principalID))
	if err != nil {
		switch {
		case writeVersionConflict(w, err):
		case errors.Is(err, domain.ErrRequirementNotFound):
			writeError(w, http.StatusNotFound, "filing requirement not found")
		case errors.Is(err, domain.ErrAlreadyConfirmed):
			writeError(w, http.StatusConflict, "filing requirement is already confirmed")
		case errors.Is(err, domain.ErrNotSubmitted):
			writeError(w, http.StatusConflict, domain.ErrNotSubmitted.Error())
		case errors.Is(err, domain.ErrSegregationOfDuties):
			writeCoded(w, http.StatusForbidden, codeSegregationOfDuties, domain.ErrSegregationOfDuties.Error())
		default:
			h.logger.Error("confirm filing requirement failed", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "failed to confirm filing requirement")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.flagged(f))
}

// Reject records that the authority rejected a submitted filing
// (POST /{id}/reject). The filing can then be corrected and submitted again.
// Like a confirmation, the authority's answer is recorded by someone other
// than the submitter; the store re-checks that under the row lock.
func (h *Handler) Reject(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.store.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrRequirementNotFound) {
			writeError(w, http.StatusNotFound, "filing requirement not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch filing requirement")
		return
	}
	var req domain.RejectFilingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.RejectionReason, req.EvidenceRef = strings.TrimSpace(req.RejectionReason), strings.TrimSpace(req.EvidenceRef)
	if req.RejectionReason == "" {
		writeError(w, http.StatusBadRequest, "rejection_reason is required")
		return
	}
	if len(req.RejectionReason) > 2000 || len(req.EvidenceRef) > maxRefLen {
		writeError(w, http.StatusBadRequest, "rejection_reason is at most 2000 characters and evidence_ref at most 200")
		return
	}
	if !h.checkAllowed(w, r, principalID, existing.LegalEntityID, ActionFilingReject) {
		return
	}
	if existing.SubmittedBy != nil && *existing.SubmittedBy == principalID {
		writeCoded(w, http.StatusForbidden, codeSegregationOfDuties, domain.ErrSegregationOfDuties.Error())
		return
	}
	f, err := h.store.Reject(r.Context(), id, &req, eventMeta(r, principalID))
	if err != nil {
		switch {
		case writeVersionConflict(w, err):
		case errors.Is(err, domain.ErrRequirementNotFound):
			writeError(w, http.StatusNotFound, "filing requirement not found")
		case errors.Is(err, domain.ErrNotSubmittedForRejection):
			writeError(w, http.StatusConflict, domain.ErrNotSubmittedForRejection.Error())
		case errors.Is(err, domain.ErrSegregationOfDuties):
			writeCoded(w, http.StatusForbidden, codeSegregationOfDuties, domain.ErrSegregationOfDuties.Error())
		default:
			h.logger.Error("reject filing requirement failed", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "failed to record the rejection")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.flagged(f))
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (h *Handler) MarkOverdue(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}

	existing, err := h.store.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrRequirementNotFound) {
			writeError(w, http.StatusNotFound, "filing requirement not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch filing requirement")
		return
	}

	if !h.checkAllowed(w, r, principalID, existing.LegalEntityID, ActionFilingMarkOverdue) {
		return
	}

	todayStr := time.Now().Format("2006-01-02")
	f, err := h.store.MarkOverdue(r.Context(), id, todayStr, eventMeta(r, principalID))
	if err != nil {
		if writeVersionConflict(w, err) {
			return
		}
		if errors.Is(err, domain.ErrRequirementNotFound) {
			writeError(w, http.StatusNotFound, "filing requirement not found")
			return
		}
		if errors.Is(err, domain.ErrAlreadyOverdue) {
			writeError(w, http.StatusConflict, "filing requirement is already marked overdue")
			return
		}
		h.logger.Error("mark filing overdue failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to mark filing requirement overdue")
		return
	}
	writeJSON(w, http.StatusOK, h.flagged(f))
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeCoded is writeError plus a stable machine-readable code (the "error"
// field keeps its existing human-readable meaning).
func writeCoded(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}
