package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/payroll-exceptions-svc/internal/domain"
	"zoiko.io/payroll-exceptions-svc/internal/employee"
	svcmiddleware "zoiko.io/payroll-exceptions-svc/internal/middleware"
)

type Store interface {
	CreateException(ctx context.Context, e *domain.PayrollException) (created bool, err error)
	GetException(ctx context.Context, exceptionID string) (*domain.PayrollException, error)
	ListExceptions(ctx context.Context, payrollRunID, employeeID, status, severity string) ([]domain.PayrollException, error)
	ResolveException(ctx context.Context, exceptionID, notes, resolvedBy, newStatus string, evidenceRef *string) error
	AssignException(ctx context.Context, exceptionID, assignee string, dueAt *time.Time) error
	GetReleaseBlockers(ctx context.Context, payrollRunID string) (*domain.ReleaseBlockerSummary, error)
}

type Publisher interface {
	PublishExceptionRaised(ctx context.Context, correlationID, legalEntityID, actorID string, e domain.PayrollException)
	PublishExceptionResolved(ctx context.Context, correlationID, legalEntityID string, e domain.PayrollException)
	PublishBlockerFlagged(ctx context.Context, correlationID, tenantID, legalEntityID, actorID, payrollRunID string, blockerCount int)
}

type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

type EmployeeValidator interface {
	ValidateEmployee(ctx context.Context, tenantID, principalID, employeeID string) (*employee.Employee, error)
}

const (
	actionExceptionRaise   = "EXCEPTION_RAISE"
	actionExceptionView    = "EXCEPTION_VIEW"
	actionExceptionResolve = "EXCEPTION_RESOLVE"
	actionExceptionWaive   = "EXCEPTION_WAIVE"
)

type Handler struct {
	store     Store
	publisher Publisher
	authz     AuthZClient
	employee  EmployeeValidator
	log       *zap.Logger
}

func New(store Store, publisher Publisher, authz AuthZClient, empValidator EmployeeValidator, log *zap.Logger) *Handler {
	return &Handler{
		store:     store,
		publisher: publisher,
		authz:     authz,
		employee:  empValidator,
		log:       log,
	}
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/payroll-exceptions", func(r chi.Router) {
		r.Post("/", h.RaiseException)
		r.Get("/", h.ListExceptions)
		r.Get("/{id}", h.GetException)
		r.Post("/{id}/resolve", h.ResolveException)
		r.Post("/{id}/waive", h.WaiveException)
		r.Post("/{id}/assign", h.AssignException)
		r.Get("/blockers/{payroll_run_id}", h.GetReleaseBlockers)
	})
}

// ── POST /v1/payroll-exceptions ──────────────────────────────────────────────────

func (h *Handler) RaiseException(w http.ResponseWriter, r *http.Request) {
	var req domain.RaiseExceptionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}

	if req.PayrollRunID == "" || req.ExceptionCode == "" || req.Severity == "" || req.Description == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "payroll_run_id, exception_code, severity, description are required")
		return
	}

	if req.Severity != "BLOCKER" && req.Severity != "CRITICAL" && req.Severity != "WARNING" {
		writeError(w, http.StatusBadRequest, "invalid_severity", "severity must be BLOCKER, CRITICAL, or WARNING")
		return
	}
	if req.CorrelationID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "correlation_id is required")
		return
	}

	assignee, dueAt, msg := parseTriage(req.Assignee, req.DueAt)
	if msg != "" {
		writeError(w, http.StatusBadRequest, "invalid_triage", msg)
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	legalEntityID := "GLOBAL"

	if req.EmployeeID != nil && *req.EmployeeID != "" {
		var resolveOK bool
		legalEntityID, resolveOK = h.resolveEmployeeEntity(w, r, tenantID, principalID, *req.EmployeeID)
		if !resolveOK {
			return
		}
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionExceptionRaise); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	details := req.DetailsJSON
	if details == "" {
		details = "{}"
	}

	exc := &domain.PayrollException{
		ExceptionID:   uuid.NewString(),
		TenantID:      tenantID,
		PayrollRunID:  req.PayrollRunID,
		EmployeeID:    req.EmployeeID,
		ExceptionCode: req.ExceptionCode,
		Severity:      req.Severity,
		Description:   req.Description,
		DetailsJSON:   details,
		Status:        "OPEN",
		CorrelationID: req.CorrelationID,
		CreatedAt:     time.Now().UTC(),
		Assignee:      assignee,
		DueAt:         dueAt,
	}

	created, err := h.store.CreateException(r.Context(), exc)
	if err != nil {
		h.log.Error("failed to create exception", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	if !created {
		writeJSON(w, http.StatusOK, exc)
		return
	}

	correlationID := getCorrelationID(r)
	eventLegalEntityID := legalEntityID
	if eventLegalEntityID == "GLOBAL" {
		eventLegalEntityID = ""
	}
	h.publisher.PublishExceptionRaised(r.Context(), correlationID, eventLegalEntityID, principalID, *exc)

	if exc.Severity == "BLOCKER" {
		h.publisher.PublishBlockerFlagged(r.Context(), correlationID, tenantID, eventLegalEntityID, principalID, exc.PayrollRunID, 1)
	}

	writeJSON(w, http.StatusCreated, exc)
}

// ── GET /v1/payroll-exceptions ───────────────────────────────────────────────────

func (h *Handler) ListExceptions(w http.ResponseWriter, r *http.Request) {
	payrollRunID := r.URL.Query().Get("payroll_run_id")
	employeeID := r.URL.Query().Get("employee_id")
	status := r.URL.Query().Get("status")
	severity := r.URL.Query().Get("severity")

	_, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	list, err := h.store.ListExceptions(r.Context(), payrollRunID, employeeID, status, severity)
	if err != nil {
		h.log.Error("failed to list exceptions", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	if list == nil {
		list = []domain.PayrollException{}
	}
	writeJSON(w, http.StatusOK, list)
}

// ── GET /v1/payroll-exceptions/{id} ──────────────────────────────────────────────

func (h *Handler) GetException(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	_, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	exc, err := h.store.GetException(r.Context(), id)
	if errors.Is(err, domain.ErrExceptionNotFound) {
		writeError(w, http.StatusNotFound, "exception_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("failed to fetch exception", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	writeJSON(w, http.StatusOK, exc)
}

// ── POST /v1/payroll-exceptions/{id}/resolve ─────────────────────────────────────

func (h *Handler) ResolveException(w http.ResponseWriter, r *http.Request) {
	h.handleExceptionResolution(w, r, "RESOLVED", actionExceptionResolve)
}

// ── POST /v1/payroll-exceptions/{id}/waive ───────────────────────────────────────

func (h *Handler) WaiveException(w http.ResponseWriter, r *http.Request) {
	h.handleExceptionResolution(w, r, "WAIVED", actionExceptionWaive)
}

func (h *Handler) handleExceptionResolution(w http.ResponseWriter, r *http.Request, targetStatus, actionType string) {
	id := chi.URLParam(r, "id")

	var req domain.ResolveExceptionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}

	if req.ResolutionNotes == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "resolution_notes are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	exc, err := h.store.GetException(r.Context(), id)
	if errors.Is(err, domain.ErrExceptionNotFound) {
		writeError(w, http.StatusNotFound, "exception_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("failed to fetch exception for resolution", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	legalEntityID := "GLOBAL"
	if exc.EmployeeID != nil && *exc.EmployeeID != "" {
		tenantID := svcmiddleware.TenantFromContext(r.Context())
		var resolveOK bool
		legalEntityID, resolveOK = h.resolveEmployeeEntity(w, r, tenantID, principalID, *exc.EmployeeID)
		if !resolveOK {
			return
		}
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionType); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	evidence := optTrim(req.EvidenceRef)
	if evidence != nil && len(*evidence) > 2000 {
		writeError(w, http.StatusBadRequest, "invalid_evidence", "evidence_ref must be at most 2000 characters")
		return
	}

	if err := h.store.ResolveException(r.Context(), id, req.ResolutionNotes, principalID, targetStatus, evidence); err != nil {
		if errors.Is(err, domain.ErrAlreadyResolved) {
			writeError(w, http.StatusConflict, "already_resolved", err.Error())
			return
		}
		h.log.Error("failed to resolve exception", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	now := time.Now().UTC()
	exc.Status = targetStatus
	exc.ResolutionNotes = &req.ResolutionNotes
	exc.ResolvedBy = &principalID
	exc.ResolvedAt = &now
	exc.EvidenceRef = evidence

	correlationID := getCorrelationID(r)
	eventLegalEntityID := legalEntityID
	if eventLegalEntityID == "GLOBAL" {
		eventLegalEntityID = ""
	}
	h.publisher.PublishExceptionResolved(r.Context(), correlationID, eventLegalEntityID, *exc)

	writeJSON(w, http.StatusOK, exc)
}

// ── GET /v1/payroll-exceptions/blockers/{payroll_run_id} ─────────────────────────

func (h *Handler) GetReleaseBlockers(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "payroll_run_id")

	_, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	summary, err := h.store.GetReleaseBlockers(r.Context(), runID)
	if err != nil {
		h.log.Error("failed to query release blockers", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}

	writeJSON(w, http.StatusOK, summary)
}

// ── Helpers ──────────────────────────────────────────────────────────────────────

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return "", false
	}
	return principalID, true
}

// resolveEmployeeEntity confirms an employee exists and returns their real
// legal entity, to be used as the authorization scope for the action being
// performed. Fails closed: if employee-master-svc is unreachable or returns
// anything other than a clean "not found," the request is rejected (503)
// rather than proceeding under a placeholder entity that authorization
// would evaluate meaninglessly — prior versions of these call sites either
// logged a warning and proceeded, or discarded the error entirely.
func (h *Handler) resolveEmployeeEntity(w http.ResponseWriter, r *http.Request, tenantID, principalID, employeeID string) (string, bool) {
	if h.employee == nil {
		return "GLOBAL", true
	}
	emp, err := h.employee.ValidateEmployee(r.Context(), tenantID, principalID, employeeID)
	if err != nil {
		if errors.Is(err, domain.ErrEmployeeNotFound) {
			writeError(w, http.StatusBadRequest, "employee_invalid", err.Error())
			return "", false
		}
		h.log.Error("employee validation failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "employee_validation_failed", domain.ErrEmployeeValidationFailed.Error())
		return "", false
	}
	if emp == nil || emp.LegalEntityID == "" {
		return "GLOBAL", true
	}
	return emp.LegalEntityID, true
}

func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
	} else {
		writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
	}
}

func getCorrelationID(r *http.Request) string {
	cid := r.Header.Get("X-Correlation-ID")
	if cid == "" {
		return uuid.NewString()
	}
	return cid
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error_code":    code,
		"error_message": msg,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
