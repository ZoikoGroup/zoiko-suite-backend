package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/domain"
)

const (
	// actionFormManage gates CreateForm — the form owner's own act of
	// authorship. actionFormApprove gates PublishForm/RetireForm — the
	// separate target-domain-mapping approver role the doc names.
	// actionFormSubmit gates the submission lifecycle (SaveDraft,
	// SubmitForm, ValidateSubmission) — a different population again,
	// whoever is filling out the form. actionFormRead gates the two
	// queries.
	actionFormManage  = "FORM_MANAGE"
	actionFormApprove = "FORM_APPROVE"
	actionFormSubmit  = "FORM_SUBMIT"
	actionFormRead    = "FORM_READ"
)

type createFormRequest struct {
	LegalEntityID   string   `json:"legal_entity_id"`
	Name            string   `json:"name"`
	BusinessPurpose string   `json:"business_purpose"`
	TargetDomain    string   `json:"target_domain"`
	Schema          []string `json:"schema,omitempty"`
}

// CreateForm creates a new DRAFT form definition — BIZ-04's own
// CreateForm command. The caller becomes the owner.
func (h *Handler) CreateForm(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID, ok := h.requireCorrelationID(w, r)
	if !ok {
		return
	}
	var req createFormRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	if req.LegalEntityID == "" || req.Name == "" || req.BusinessPurpose == "" || req.TargetDomain == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_fields"})
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, req.LegalEntityID, actionFormManage, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	form, created, err := h.store.CreateForm(r.Context(), domain.CreateFormParams{
		TenantID: tenantID, LegalEntityID: req.LegalEntityID, Name: req.Name, BusinessPurpose: req.BusinessPurpose,
		TargetDomain: req.TargetDomain, Schema: req.Schema, OwnerPrincipalID: actor, CorrelationID: correlationID,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, r, status, form)
}

// GetForm — BIZ-04's own GetForm query.
func (h *Handler) GetForm(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	form, err := h.store.GetForm(r.Context(), tenantID, chi.URLParam(r, "form_id"))
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormRead, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, form)
}

// PublishForm — BIZ-04's own PublishForm command. Fetched (read-only)
// BEFORE authorization and BEFORE the mutation, same
// fetch-then-authorize-then-mutate discipline as every handler in this
// platform.
func (h *Handler) PublishForm(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID, ok := h.requireCorrelationID(w, r)
	if !ok {
		return
	}
	formID := chi.URLParam(r, "form_id")
	existing, err := h.store.GetForm(r.Context(), tenantID, formID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, existing.LegalEntityID, actionFormApprove, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	published, err := h.store.PublishForm(r.Context(), domain.PublishFormParams{
		FormID: formID, TenantID: tenantID, ActorPrincipalID: actor, CorrelationID: correlationID,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, published)
}

// RetireForm — BIZ-04's own RetireForm command (filling a real gap in
// the doc's command list — see internal/store/form_store.go's own doc
// comment on RetireForm for why this is a fill, not an invention).
func (h *Handler) RetireForm(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID, ok := h.requireCorrelationID(w, r)
	if !ok {
		return
	}
	formID := chi.URLParam(r, "form_id")
	existing, err := h.store.GetForm(r.Context(), tenantID, formID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, existing.LegalEntityID, actionFormApprove, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	retired, err := h.store.RetireForm(r.Context(), domain.RetireFormParams{
		FormID: formID, TenantID: tenantID, ActorPrincipalID: actor, CorrelationID: correlationID,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, retired)
}

type saveDraftRequest struct {
	SubmittedValues    map[string]string `json:"submitted_values,omitempty"`
	ConsentAttestation string            `json:"consent_attestation,omitempty"`
}

// SaveDraft — BIZ-04's own SaveDraft command. Mounted twice: POST
// /v1/forms/{form_id}/drafts creates the first draft; POST
// /v1/form-submissions/{submission_id}/drafts updates an existing one —
// the URL names whichever id it has.
func (h *Handler) SaveDraft(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID, ok := h.requireCorrelationID(w, r)
	if !ok {
		return
	}
	var req saveDraftRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}

	formID := chi.URLParam(r, "form_id")
	submissionID := chi.URLParam(r, "submission_id")
	var legalEntityID string
	if formID != "" {
		form, err := h.store.GetForm(r.Context(), tenantID, formID)
		if err != nil {
			h.writeFormErr(w, r, err)
			return
		}
		legalEntityID = form.LegalEntityID
	} else {
		existing, err := h.store.GetSubmission(r.Context(), tenantID, submissionID)
		if err != nil {
			h.writeFormErr(w, r, err)
			return
		}
		form, err := h.store.GetForm(r.Context(), tenantID, existing.FormID)
		if err != nil {
			h.writeFormErr(w, r, err)
			return
		}
		legalEntityID = form.LegalEntityID
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, legalEntityID, actionFormSubmit, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	submission, err := h.store.SaveDraft(r.Context(), domain.SaveDraftParams{
		SubmissionID: submissionID, FormID: formID, TenantID: tenantID, SubmitterPrincipalID: actor,
		CorrelationID: correlationID, SubmittedValues: req.SubmittedValues, ConsentAttestation: req.ConsentAttestation,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	status := http.StatusOK
	if submissionID == "" {
		status = http.StatusCreated
	}
	writeJSON(w, r, status, submission)
}

// SubmitForm — BIZ-04's own SubmitForm command.
func (h *Handler) SubmitForm(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID, ok := h.requireCorrelationID(w, r)
	if !ok {
		return
	}
	submissionID := chi.URLParam(r, "submission_id")
	existing, err := h.store.GetSubmission(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	form, err := h.store.GetForm(r.Context(), tenantID, existing.FormID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormSubmit, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	submitted, err := h.store.SubmitForm(r.Context(), domain.SubmitFormParams{
		SubmissionID: submissionID, TenantID: tenantID, ActorPrincipalID: actor, CorrelationID: correlationID,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, submitted)
}

// ValidateSubmission — BIZ-04's own ValidateSubmission command.
func (h *Handler) ValidateSubmission(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID, ok := h.requireCorrelationID(w, r)
	if !ok {
		return
	}
	submissionID := chi.URLParam(r, "submission_id")
	existing, err := h.store.GetSubmission(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	form, err := h.store.GetForm(r.Context(), tenantID, existing.FormID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormSubmit, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	validated, err := h.store.ValidateSubmission(r.Context(), domain.ValidateSubmissionParams{
		SubmissionID: submissionID, TenantID: tenantID, ActorPrincipalID: actor, CorrelationID: correlationID,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, validated)
}

// GetSubmission — BIZ-04's own GetSubmission query.
func (h *Handler) GetSubmission(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	submissionID := chi.URLParam(r, "submission_id")
	submission, err := h.store.GetSubmission(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	form, err := h.store.GetForm(r.Context(), tenantID, submission.FormID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormRead, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, submission)
}

type supersedeSubmissionRequest struct {
	NewSubmissionID string `json:"new_submission_id"`
}

// SupersedeSubmission — BIZ-04's own SupersedeSubmission command. The
// submissionID in the URL is the PREVIOUS (currently governing)
// submission; the replacement is named in the body.
func (h *Handler) SupersedeSubmission(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID, ok := h.requireCorrelationID(w, r)
	if !ok {
		return
	}
	var req supersedeSubmissionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	submissionID := chi.URLParam(r, "submission_id")
	existing, err := h.store.GetSubmission(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	form, err := h.store.GetForm(r.Context(), tenantID, existing.FormID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormSubmit, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	superseded, err := h.store.SupersedeSubmission(r.Context(), domain.SupersedeSubmissionParams{
		PreviousSubmissionID: submissionID, NewSubmissionID: req.NewSubmissionID, TenantID: tenantID,
		ActorPrincipalID: actor, CorrelationID: correlationID,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, superseded)
}

type routeToDomainRequest struct {
	CommandReference string `json:"command_reference,omitempty"`
	ResultReference  string `json:"result_reference,omitempty"`
	Outcome          string `json:"outcome"`
	FailureReason    string `json:"failure_reason,omitempty"`
}

// RouteToDomain — BIZ-04's own RouteToDomain command.
func (h *Handler) RouteToDomain(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID, ok := h.requireCorrelationID(w, r)
	if !ok {
		return
	}
	var req routeToDomainRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json"})
		return
	}
	if req.Outcome != "SUCCEEDED" && req.Outcome != "FAILED" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_outcome"})
		return
	}
	submissionID := chi.URLParam(r, "submission_id")
	existing, err := h.store.GetSubmission(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	form, err := h.store.GetForm(r.Context(), tenantID, existing.FormID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormSubmit, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	route, err := h.store.RouteToDomain(r.Context(), domain.RouteToDomainParams{
		SubmissionID: submissionID, TenantID: tenantID, ActorPrincipalID: actor, CorrelationID: correlationID,
		CommandReference: req.CommandReference, ResultReference: req.ResultReference, Outcome: req.Outcome, FailureReason: req.FailureReason,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, route)
}

// GetSubmissionVersion — BIZ-04's own GetSubmissionVersion query.
func (h *Handler) GetSubmissionVersion(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	submissionID := chi.URLParam(r, "submission_id")
	existing, err := h.store.GetSubmission(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	form, err := h.store.GetForm(r.Context(), tenantID, existing.FormID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormRead, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	version, err := h.store.GetSubmissionVersion(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, version)
}

// GetValidationResult — BIZ-04's own GetValidationResult query.
func (h *Handler) GetValidationResult(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	submissionID := chi.URLParam(r, "submission_id")
	existing, err := h.store.GetSubmission(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	form, err := h.store.GetForm(r.Context(), tenantID, existing.FormID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormRead, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	result, err := h.store.GetValidationResult(r.Context(), tenantID, submissionID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, result)
}

// ListPendingSubmissions — BIZ-04's own ListPendingSubmissions query,
// scoped to one form so authorization stays meaningful.
func (h *Handler) ListPendingSubmissions(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	formID := chi.URLParam(r, "form_id")
	form, err := h.store.GetForm(r.Context(), tenantID, formID)
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), actor, form.LegalEntityID, actionFormRead, ""); err != nil {
		h.writeFormAuthzErr(w, r, err)
		return
	}

	limit := getIntQuery(r, "limit", 50)
	if limit > 200 {
		limit = 200
	}

	var cursor *domain.PaginationCursor
	if cursorStr := r.URL.Query().Get("cursor"); cursorStr != "" {
		c, err := domain.DecodePaginationCursor(cursorStr)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":   "invalid_cursor",
				"message": "cursor is not valid",
			})
			return
		}
		cursor = c
	}

	pending, nextCursor, err := h.store.ListPendingSubmissions(r.Context(), tenantID, formID, domain.ListPendingSubmissionsParams{
		TenantID: tenantID,
		FormID:   formID,
		Limit:    limit,
		Cursor:   cursor,
	})
	if err != nil {
		h.writeFormErr(w, r, err)
		return
	}
	if pending == nil {
		pending = []*domain.FormSubmission{}
	}

	type listResponse struct {
		Records    []*domain.FormSubmission `json:"records"`
		NextCursor string                   `json:"next_cursor,omitempty"`
	}

	resp := listResponse{
		Records: pending,
	}
	if nextCursor != nil {
		if encoded, err := domain.EncodePaginationCursor(nextCursor); err == nil {
			resp.NextCursor = encoded
		}
	}

	writeJSON(w, r, http.StatusOK, resp)
}

func (h *Handler) writeFormErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrFormNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "form_not_found"})
	case errors.Is(err, domain.ErrFormSubmissionNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "form_submission_not_found"})
	case errors.Is(err, domain.ErrFormRetired):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "form_retired"})
	case errors.Is(err, domain.ErrFormNotDraft):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "form_not_draft"})
	case errors.Is(err, domain.ErrFormNotPublished):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "form_not_published"})
	case errors.Is(err, domain.ErrFormAlreadyRetired):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "form_already_retired"})
	case errors.Is(err, domain.ErrFormSelfPublish):
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "self_publish_not_allowed"})
	case errors.Is(err, domain.ErrFormSubmissionNotDraft):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "submission_not_draft"})
	case errors.Is(err, domain.ErrFormSubmissionNotSubmitted):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "submission_not_submitted"})
	case errors.Is(err, domain.ErrFormSubmissionNotAccepted):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "submission_not_accepted"})
	case errors.Is(err, domain.ErrFormSubmissionNotAcceptedOrRejected):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "submission_not_accepted_or_rejected"})
	case errors.Is(err, domain.ErrFormSubmissionAlreadySuperseded):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "submission_already_superseded"})
	case errors.Is(err, domain.ErrFormSubmissionsBelongToDifferentForms):
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "submissions_belong_to_different_forms"})
	case errors.Is(err, domain.ErrFormSubmissionNotYetValidated):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not_yet_validated"})
	default:
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "store_unavailable"})
	}
}

func (h *Handler) writeFormAuthzErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "authorization_unavailable"})
}

// =============================================================================
// WFC-04: Cases (WF-2)
// =============================================================================

type createCaseRequest struct {
	WorkflowInstanceID    *string `json:"workflow_instance_id,omitempty"`
	LegalEntityID         string  `json:"legal_entity_id,omitempty"` // required for a case not linked to a workflow
	CaseFamily            string  `json:"case_family"`               // FINANCIAL, PAYROLL_HR, LEGAL_COMPLIANCE, SECURITY_PRIVACY, OPERATIONAL
	CaseType              string  `json:"case_type"`                 // INVESTIGATION, DISPUTE, EXCEPTION, etc.
	Title                 string  `json:"title"`
	Description           string  `json:"description"`
	Severity              string  `json:"severity,omitempty"`        // LOW, MEDIUM (default), HIGH, CRITICAL
	Confidentiality       string  `json:"confidentiality,omitempty"` // INTERNAL (default), RESTRICTED, PRIVILEGED
	AssignedToPrincipalID *string `json:"assigned_to_principal_id,omitempty"`
	// What opened the case (R-001 §6.3), e.g. obligations-svc's escalation
	// relay: OBLIGATION_CLOCK / clock id / milestone. One source milestone
	// opens one case; a retry answers 200 with it.
	SourceType string `json:"source_type,omitempty"`
	SourceID   string `json:"source_id,omitempty"`
	Milestone  string `json:"milestone,omitempty"`
}

var (
	caseFamilies        = map[string]bool{"FINANCIAL": true, "PAYROLL_HR": true, "LEGAL_COMPLIANCE": true, "SECURITY_PRIVACY": true, "OPERATIONAL": true}
	caseSeverities      = map[string]bool{"LOW": true, "MEDIUM": true, "HIGH": true, "CRITICAL": true}
	caseConfidentiality = map[string]bool{"INTERNAL": true, "RESTRICTED": true, "PRIVILEGED": true}
)

// actionCaseOpen is the action a case open is authorized with, on the case's
// legal entity (WF-S2; svc-obligations holds it for its escalation relay,
// authorization-svc 000044).
const actionCaseOpen = "CASE_OPEN"

// actionCaseManage authorizes a case status change (triage, progress, wait,
// resolve, close, reopen) on the case's own legal entity (access-control
// 000079). Until 28 Dec 2026 a status change needed only WORKFLOW_READ at the
// platform scope, so a read grant could close any case in the tenant.
const actionCaseManage = "CASE_MANAGE"

// normalise fills the defaults and returns the first missing or invalid field.
// A case opened from a source milestone with no case_type takes
// <SOURCE_TYPE>_ESCALATION (OBLIGATION_CLOCK_ESCALATION for obligations-svc).
func (req *createCaseRequest) normalise() (field, problem string) {
	if (req.SourceType == "") != (req.SourceID == "") || (req.Milestone != "" && req.SourceType == "") {
		return "source_type", "source_type and source_id go together (milestone needs both)"
	}
	if req.CaseType == "" && req.SourceType != "" && req.Milestone != "" {
		req.CaseType = strings.ToUpper(req.SourceType) + "_ESCALATION"
	}
	switch {
	case req.CaseFamily == "":
		return "case_family", "missing"
	case !caseFamilies[req.CaseFamily]:
		return "case_family", "must be FINANCIAL, PAYROLL_HR, LEGAL_COMPLIANCE, SECURITY_PRIVACY or OPERATIONAL"
	case req.CaseType == "":
		return "case_type", "missing"
	case req.Title == "":
		return "title", "missing"
	case req.Severity != "" && !caseSeverities[req.Severity]:
		return "severity", "must be LOW, MEDIUM, HIGH or CRITICAL"
	case req.Confidentiality != "" && !caseConfidentiality[req.Confidentiality]:
		return "confidentiality", "must be INTERNAL, RESTRICTED or PRIVILEGED"
	}
	return "", ""
}

// CreateCase handles POST /v1/cases.
//
// A case is linked to a workflow (its legal entity is the workflow's) or
// stands alone with legal_entity_id, which tenant-entity-registry-svc must
// confirm in the caller's tenant. Opening one needs CASE_OPEN on that entity
// (it used to need only WORKFLOW_READ, on no entity). 201 opened; 200 the case
// this source milestone already opened.
func (h *Handler) CreateCase(w http.ResponseWriter, r *http.Request) {
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	var req createCaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "bad_request", "invalid JSON body", correlationID, nil)
		return
	}
	if field, problem := req.normalise(); field != "" {
		code := "invalid_field"
		if problem == "missing" {
			code = "missing_field"
		}
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": code, "field": field, "detail": problem})
		return
	}

	legalEntityID := strings.ToLower(strings.TrimSpace(req.LegalEntityID))
	if req.WorkflowInstanceID != nil {
		wf, err := h.store.FindWorkflowByID(r.Context(), *req.WorkflowInstanceID)
		if err != nil {
			writeStoreErr(w, r, h.log, err, correlationID, "CreateCase")
			return
		}
		if legalEntityID != "" && !strings.EqualFold(legalEntityID, wf.LegalEntityID) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "legal_entity_mismatch",
				"detail": "legal_entity_id differs from the linked workflow's legal entity"})
			return
		}
		legalEntityID = wf.LegalEntityID
	} else {
		if legalEntityID == "" {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": "legal_entity_id",
				"detail": "required when the case is not linked to a workflow"})
			return
		}
		if !isValidUUID(legalEntityID) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_uuid", "field": "legal_entity_id"})
			return
		}
		if h.registry != nil {
			if err := h.registry.CheckEntity(r.Context(), tenantID, legalEntityID); err != nil {
				writeStoreErr(w, r, h.log, err, correlationID, "CreateCase")
				return
			}
		}
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionCaseOpen, principalID); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, r, http.StatusForbidden, "authorization_denied", "principal is not authorized for "+actionCaseOpen+" on this legal entity",
				correlationID, map[string]any{"action_type": actionCaseOpen})
			return
		}
		h.log.Error("CreateCase: authorization-svc unavailable — failing closed", zap.String("correlation_id", correlationID), zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "authorization_service_unavailable", "authorization service unavailable", correlationID,
			map[string]any{"retryable": true})
		return
	}

	c, created, err := h.store.CreateCase(r.Context(), domain.CreateCaseParams{
		TenantID:             tenantID,
		LegalEntityID:        legalEntityID,
		WorkflowInstanceID:   req.WorkflowInstanceID,
		CaseFamily:           domain.CaseFamily(req.CaseFamily),
		CaseType:             req.CaseType,
		Severity:             domain.CaseSeverity(req.Severity),
		Confidentiality:      domain.CaseConfidentiality(req.Confidentiality),
		Title:                req.Title,
		Description:          req.Description,
		AssignedToPrincipal:  req.AssignedToPrincipalID,
		CreatedByPrincipalID: principalID,
		CorrelationID:        correlationID,
		SourceType:           req.SourceType,
		SourceID:             req.SourceID,
		Milestone:            req.Milestone,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "CreateCase")
		return
	}

	h.log.Info("case opened",
		zap.String("case_id", c.CaseID),
		zap.String("case_type", c.CaseType),
		zap.Bool("created", created),
		zap.String("correlation_id", correlationID),
	)
	w.Header().Set("Location", "/v1/cases/"+c.CaseID)
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSONWithETag(w, r, status, c, c.RowVersion)
}

// GetCase handles GET /v1/cases/{case_id}.
func (h *Handler) GetCase(w http.ResponseWriter, r *http.Request) {
	caseID := chi.URLParam(r, "case_id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}

	c, err := h.store.FindCaseByID(r.Context(), caseID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "GetCase")
		return
	}

	if !h.authorizeRead(w, r, nil, principalID, r.Header.Get("X-Correlation-ID"), "GetCase") {
		return
	}

	writeJSONWithETag(w, r, http.StatusOK, c, c.RowVersion)
}

// ListCases handles GET /v1/cases.
//
// Answers {records, next_cursor} like the service's other lists (API-4),
// newest first; pass next_cursor back as ?cursor= for the next page, which
// keeps its place when new cases open meanwhile. Until 28 Dec 2026 it answered
// a bare array paged by ?offset= (still honoured when no cursor is given).
func (h *Handler) ListCases(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	if !h.authorizeRead(w, r, nil, principalID, r.Header.Get("X-Correlation-ID"), "ListCases") {
		return
	}

	limit := getIntQuery(r, "limit", 50)
	if limit > 200 {
		limit = 200
	}

	if limit < 1 {
		limit = 50
	}

	// One more row than the page tells whether another page follows.
	filter := domain.ListCasesFilter{
		TenantID:      tenantID,
		LegalEntityID: r.URL.Query().Get("legal_entity_id"),
		CaseType:      r.URL.Query().Get("case_type"),
		CaseState:     domain.CaseState(r.URL.Query().Get("case_state")),
		Limit:         limit + 1,
		Offset:        getIntQuery(r, "offset", 0),
	}
	if cursorStr := r.URL.Query().Get("cursor"); cursorStr != "" {
		c, err := domain.DecodePaginationCursor(cursorStr)
		var after time.Time
		if err == nil && c != nil {
			after, err = time.Parse(time.RFC3339Nano, c.StartedAt)
		}
		if err != nil || c == nil || !isValidUUID(c.InstanceID) {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_cursor", "message": "cursor is not valid"})
			return
		}
		filter.AfterCreatedAt, filter.AfterID = &after, c.InstanceID
	}

	if wfID := r.URL.Query().Get("workflow_instance_id"); wfID != "" {
		filter.WorkflowInstanceID = &wfID
	}

	// case_family narrows the list to one family (e.g. PAYROLL_HR). An unknown
	// value is refused rather than ignored: ignoring it would return every
	// family's cases to a caller who asked for one.
	if fam := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("case_family"))); fam != "" {
		if !caseFamilies[fam] {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "case_family",
				"detail": "must be FINANCIAL, PAYROLL_HR, LEGAL_COMPLIANCE, SECURITY_PRIVACY or OPERATIONAL"})
			return
		}
		filter.CaseFamily = domain.CaseFamily(fam)
	}

	results, err := h.store.ListCases(r.Context(), filter)
	if err != nil {
		writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "ListCases")
		return
	}

	if results == nil {
		results = []*domain.Case{}
	}
	type listResponse struct {
		Records    []*domain.Case `json:"records"`
		NextCursor string         `json:"next_cursor,omitempty"`
	}
	resp := listResponse{Records: results}
	if len(results) > limit {
		last := results[limit-1]
		resp.Records = results[:limit]
		if encoded, err := domain.EncodePaginationCursor(&domain.PaginationCursor{
			StartedAt:  last.CreatedAt.UTC().Format(time.RFC3339Nano),
			InstanceID: last.CaseID,
		}); err == nil {
			resp.NextCursor = encoded
		}
	}
	writeJSON(w, r, http.StatusOK, resp)
}

type transitionCaseRequest struct {
	CaseState       string  `json:"case_state"`                 // TRIAGED, IN_PROGRESS, WAITING_INTERNAL, WAITING_EXTERNAL, RESOLVED, CLOSED, REOPENED
	ExpectedVersion int     `json:"expected_version,omitempty"` // If-Match version
	Reason          *string `json:"reason,omitempty"`           // for RESOLVED, CLOSED, REOPENED
}

// TransitionCase handles POST /v1/cases/{case_id}/status.
// Transitions a case to a new state.
func (h *Handler) TransitionCase(w http.ResponseWriter, r *http.Request) {
	caseID := chi.URLParam(r, "case_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}

	var req transitionCaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "bad_request", "invalid JSON body", correlationID, nil)
		return
	}
	if req.CaseState == "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error": "missing_field",
			"field": "case_state",
		})
		return
	}
	if !domain.CaseStates[domain.CaseState(req.CaseState)] {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{
			"error":  "invalid_field",
			"field":  "case_state",
			"detail": "case_state must be a valid case state",
		})
		return
	}

	// A resolution, closure or reopening records why (R-001 §6.3; the HR
	// console already asked for it, the service did not).
	switch domain.CaseState(req.CaseState) {
	case domain.CaseStateResolved, domain.CaseStateClosed, domain.CaseStateReopened:
		if req.Reason == nil || strings.TrimSpace(*req.Reason) == "" {
			writeError(w, r, http.StatusBadRequest, "reason_required", "a reason is required to move a case to "+req.CaseState, correlationID, map[string]any{"field": "reason"})
			return
		}
	}

	// CASE_MANAGE on the case's own legal entity. The case is read first (in
	// the caller's tenant) for that entity; an unknown case is 404 before any
	// authorization question is asked.
	existing, err := h.store.FindCaseByID(r.Context(), caseID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "TransitionCase")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCaseManage, existing.CreatedByPrincipalID); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, r, http.StatusForbidden, "authorization_denied", "principal is not authorized for "+actionCaseManage+" on this case's legal entity",
				correlationID, map[string]any{"action_type": actionCaseManage})
			return
		}
		h.log.Error("TransitionCase: authorization-svc unavailable — failing closed", zap.String("correlation_id", correlationID), zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "authorization_service_unavailable", "authorization service unavailable", correlationID,
			map[string]any{"retryable": true})
		return
	}

	// Parse If-Match: the case's own ETag ("v<row_version>", as GET and
	// every write answer it) or a bare integer. Until 28 Dec 2026 only the
	// bare integer was accepted, so echoing the ETag the service had just
	// sent was refused 400 invalid_if_match.
	expectedVersion := req.ExpectedVersion
	if match := r.Header.Get("If-Match"); match != "" {
		match = strings.TrimPrefix(strings.Trim(strings.TrimPrefix(strings.TrimSpace(match), "W/"), `"`), "v")
		if v, err := strconv.Atoi(match); err == nil && v > 0 {
			expectedVersion = v
		} else {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":  "invalid_if_match",
				"detail": `If-Match must be the case's ETag ("v<row_version>")`,
			})
			return
		}
	}

	params := domain.TransitionCaseParams{
		CaseID:           caseID,
		NewState:         domain.CaseState(req.CaseState),
		ExpectedVersion:  expectedVersion,
		ActorPrincipalID: principalID,
		CorrelationID:    correlationID,
		Reason:           req.Reason,
	}

	updated, transitioned, err := h.store.TransitionCase(r.Context(), params)
	if err != nil {
		// A stale If-Match is a failed precondition (API-3), not a 409.
		if errors.Is(err, domain.ErrConcurrencyConflict) {
			writeError(w, r, http.StatusPreconditionFailed, "precondition_failed", "the case changed since you read it: reload and try again", correlationID, nil)
			return
		}
		if errors.Is(err, domain.ErrCaseClosureBlocked) {
			writeError(w, r, http.StatusConflict, "case_closure_blocked", err.Error(), correlationID, nil)
			return
		}
		writeStoreErr(w, r, h.log, err, correlationID, "TransitionCase")
		return
	}

	h.log.Info("case state transitioned",
		zap.String("case_id", caseID),
		zap.String("new_state", string(updated.CaseState)),
		zap.Bool("transitioned", transitioned),
		zap.String("correlation_id", correlationID),
	)
	writeJSONWithETag(w, r, http.StatusOK, updated, updated.RowVersion)
}

// GetCaseWorkflow handles GET /v1/cases/{case_id}/workflow.
// Returns the linked workflow instance if any.
func (h *Handler) GetCaseWorkflow(w http.ResponseWriter, r *http.Request) {
	caseID := chi.URLParam(r, "case_id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}

	c, err := h.store.FindCaseByID(r.Context(), caseID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "GetCaseWorkflow")
		return
	}

	if !h.authorizeRead(w, r, nil, principalID, r.Header.Get("X-Correlation-ID"), "GetCaseWorkflow") {
		return
	}

	if c.WorkflowInstanceID == nil {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "no_linked_workflow"})
		return
	}

	wf, err := h.store.FindWorkflowByID(r.Context(), *c.WorkflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "GetCaseWorkflow")
		return
	}

	writeJSON(w, r, http.StatusOK, wf)
}

// =============================================================================
// ST-1/2/3: State Machine Registry
// =============================================================================

// GetStateMachine handles GET /v1/state-machines/{workflow_type}.
// Returns the state machine definition for a workflow type.
func (h *Handler) GetStateMachine(w http.ResponseWriter, r *http.Request) {
	workflowType := chi.URLParam(r, "workflow_type")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	// Authorization: WORKFLOW_READ on platform scope
	if !h.authorizeRead(w, r, nil, principalID, r.Header.Get("X-Correlation-ID"), "GetStateMachine") {
		return
	}

	// Look up the workflow definition to get its stage structure
	defs, _, err := h.store.ListWorkflowDefinitions(r.Context(), domain.ListWorkflowDefinitionsParams{
		TenantID:     tenantID,
		WorkflowType: &workflowType,
		IsActive:     ptrBool(true),
		Limit:        1,
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "GetStateMachine")
		return
	}

	if len(defs) == 0 {
		writeJSON(w, r, http.StatusNotFound, map[string]string{
			"error":  "state_machine_not_found",
			"detail": "no active workflow definition for type: " + workflowType,
		})
		return
	}

	def := defs[0]
	// Build state machine from definition stages
	states := []string{"PENDING"}
	transitions := map[string][]string{
		"PENDING": {"APPROVED", "REJECTED", "ESCALATED", "CANCELLED", "EXPIRED"},
	}

	var defStages []domain.DefinitionStage
	if len(def.StagesJSON) > 0 {
		if err := json.Unmarshal(def.StagesJSON, &defStages); err != nil {
			h.log.Warn("failed to unmarshal stages_json", zap.Error(err))
		} else {
			for _, stage := range defStages {
				states = append(states, "STAGE_"+strconv.Itoa(stage.Order))
			}
		}
	}
	states = append(states, "APPROVED", "REJECTED", "ESCALATED", "CANCELLED", "EXPIRED")

	response := map[string]any{
		"workflow_type":   def.WorkflowType,
		"definition_id":   def.WorkflowDefinitionID,
		"version":         def.Version,
		"states":          states,
		"transitions":     transitions,
		"initial_state":   "PENDING",
		"terminal_states": []string{"APPROVED", "REJECTED", "CANCELLED", "EXPIRED"},
		"requires_human":  true,
	}
	writeJSON(w, r, http.StatusOK, response)
}

// GetAvailableActions handles GET /v1/workflows/{workflow_instance_id}/available-actions.
// Returns the actions available for the current principal on this workflow.
// ST-2 endpoint.
func (h *Handler) GetAvailableActions(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	instance, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "GetAvailableActions")
		return
	}

	if instance.TenantID != tenantID {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_not_found"})
		return
	}

	// Check if principal can act on this workflow
	canAct := false
	reason := ""
	actions := []string{}

	if instance.WorkflowStatus == domain.WorkflowStatusPending {
		stage, err := h.store.FindCurrentStage(r.Context(), workflowInstanceID)
		if err != nil {
			writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "GetAvailableActions")
			return
		}

		if stage.ApproverPrincipalID == principalID {
			canAct = true
			actions = []string{"APPROVE", "REJECT", "REQUEST_CHANGES"}
		} else if stage.StageType == domain.StageTypeQuorum {
			// Check if principal is in quorum pool
			eligible, err := h.store.IsQuorumApprover(r.Context(), stage.WorkflowStageID, principalID)
			if err == nil && eligible {
				canAct = true
				actions = []string{"APPROVE", "REJECT"}
			}
		} else if instance.InitiatedBy == principalID {
			// Initiator can cancel
			canAct = true
			actions = []string{"CANCEL"}
		}

		// Approvers and admins can escalate
		if canAct || stage.ApproverPrincipalID == principalID {
			actions = append(actions, "ESCALATE", "ESCALATE_TO")
		}

		if !canAct && stage.ApproverPrincipalID != principalID {
			reason = "not the current approver for this stage"
		}
	} else if instance.WorkflowStatus == domain.WorkflowStatusEscalated {
		// Escalation target can act
		_, err := h.store.FindCurrentStage(r.Context(), workflowInstanceID)
		if err == nil && instance.EscalationTarget != nil && *instance.EscalationTarget == principalID {
			canAct = true
			actions = []string{"APPROVE", "REJECT", "REQUEST_CHANGES"}
		}
	} else if instance.WorkflowStatus == domain.WorkflowStatusApproved ||
		instance.WorkflowStatus == domain.WorkflowStatusRejected ||
		instance.WorkflowStatus == domain.WorkflowStatusCancelled ||
		instance.WorkflowStatus == domain.WorkflowStatusExpired {
		// Terminal states - no actions
		actions = []string{}
	}

	response := domain.AvailableActions{
		WorkflowInstanceID: workflowInstanceID,
		CurrentStage:       instance.CurrentStage,
		CurrentStatus:      instance.WorkflowStatus,
		Actions:            actions,
		PrincipalID:        principalID,
		CanAct:             canAct,
		Reason:             reason,
	}
	writeJSON(w, r, http.StatusOK, response)
}

// GetTransitionHistory handles GET /v1/workflows/{workflow_instance_id}/transition-history.
// Returns the complete transition history for a workflow.
// ST-3 endpoint.
func (h *Handler) GetTransitionHistory(w http.ResponseWriter, r *http.Request) {
	workflowInstanceID := chi.URLParam(r, "workflow_instance_id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	instance, err := h.store.FindWorkflowByID(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "GetTransitionHistory")
		return
	}

	if instance.TenantID != tenantID {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "workflow_not_found"})
		return
	}

	if !h.authorizeRead(w, r, instance, principalID, r.Header.Get("X-Correlation-ID"), "GetTransitionHistory") {
		return
	}

	transitions, err := h.store.GetApprovalEvidence(r.Context(), workflowInstanceID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, r.Header.Get("X-Correlation-ID"), "GetTransitionHistory")
		return
	}

	history := make([]domain.TransitionHistoryEntry, len(transitions))
	for i, t := range transitions {
		fromStage := 0
		if t.StageOrder != nil && *t.StageOrder > 0 {
			fromStage = *t.StageOrder - 1
		}
		toStage := 0
		if t.StageOrder != nil {
			toStage = *t.StageOrder
		}
		history[i] = domain.TransitionHistoryEntry{
			TransitionID:       t.WorkflowTransitionID,
			WorkflowInstanceID: t.WorkflowInstanceID,
			FromStage:          fromStage,
			ToStage:            toStage,
			FromStatus:         t.FromState,
			ToStatus:           t.ToState,
			ActorPrincipalID:   t.ActedBy,
			ActionType:         t.FromState + "->" + t.ToState,
			Rationale:          t.Rationale,
			DecisionID:         t.AccessDecisionID,
			Quorum:             nil,
			OccurredAt:         t.ActedAt,
		}
	}

	writeJSON(w, r, http.StatusOK, history)
}

// ptrBool returns a pointer to a bool.
func ptrBool(b bool) *bool {
	return &b
}

const (
	// actionWorkItemManage gates work item creation and management.
	actionWorkItemManage = "WORK_ITEM_MANAGE"
	// actionWorkItemComplete gates completing/waiving work items.
	actionWorkItemComplete = "WORK_ITEM_COMPLETE"
	// actionWorkItemRead gates work item queries.
	actionWorkItemRead = "WORK_ITEM_READ"
)

type createWorkItemRequest struct {
	TenantID            string         `json:"tenant_id"`
	LegalEntityID       string         `json:"legal_entity_id"`
	CaseID              *string        `json:"case_id,omitempty"`
	WorkflowInstanceID  *string        `json:"workflow_instance_id,omitempty"`
	ItemType            string         `json:"item_type"`
	Queue               *string        `json:"queue,omitempty"`
	Role                *string        `json:"role,omitempty"`
	AssigneePrincipalID *string        `json:"assignee_principal_id,omitempty"`
	Mandatory           bool           `json:"mandatory,omitempty"`
	CompletionSchema    map[string]any `json:"completion_schema,omitempty"`
	DueAt               *string        `json:"due_at,omitempty"`
	BulkSafe            bool           `json:"bulk_safe,omitempty"`
}

func (req createWorkItemRequest) missingField() string {
	switch {
	case req.TenantID == "":
		return "tenant_id"
	case req.LegalEntityID == "":
		return "legal_entity_id"
	case req.ItemType == "":
		return "item_type"
	default:
		return ""
	}
}

// CreateWorkItem handles POST /v1/work-items.
func (h *Handler) CreateWorkItem(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkItemManage, correlationID, "CreateWorkItem") {
		return
	}

	var req createWorkItemRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": missing})
		return
	}
	// The body's tenant is compared with the caller's verified tenant. Until
	// 26 Nov 2026 it was compared with the principal id, so every create was
	// 403 tenant_scope_mismatch.
	if h.refuseForeignTenant(w, r, req.TenantID, tenantID) {
		return
	}

	var dueAt *time.Time
	if req.DueAt != nil {
		if t, err := time.Parse(time.RFC3339, *req.DueAt); err == nil {
			dueAt = &t
		}
	}

	item, err := h.store.CreateWorkItem(r.Context(), domain.CreateWorkItemParams{
		TenantID:            req.TenantID,
		LegalEntityID:       req.LegalEntityID,
		CaseID:              req.CaseID,
		WorkflowInstanceID:  req.WorkflowInstanceID,
		ItemType:            req.ItemType,
		Queue:               req.Queue,
		Role:                req.Role,
		AssigneePrincipalID: req.AssigneePrincipalID,
		Mandatory:           req.Mandatory,
		BulkSafe:            req.BulkSafe,
		CompletionSchema:    req.CompletionSchema,
		DueAt:               dueAt,
		ActorPrincipalID:    principalID,
		CorrelationID:       correlationID,
		Meta:                h.commandMeta(r, correlationID, "CREATE_WORK_ITEM"),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "CreateWorkItem")
		return
	}
	writeJSON(w, r, http.StatusCreated, item)
}

// ListWorkItems handles GET /v1/work-items.
func (h *Handler) ListWorkItems(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeRead(w, r, nil, principalID, correlationID, "ListWorkItems") {
		return
	}

	limit := getIntQuery(r, "limit", 50)
	if limit > 200 {
		limit = 200
	}

	var cursor *domain.PaginationCursor
	if cursorStr := r.URL.Query().Get("cursor"); cursorStr != "" {
		c, err := domain.DecodePaginationCursor(cursorStr)
		if err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{
				"error":   "invalid_cursor",
				"message": "cursor is not valid",
			})
			return
		}
		cursor = c
	}

	// The list is scoped to the caller's verified tenant. It used to pass the
	// principal id here, which the uuid column refused (503).
	filter := domain.ListWorkItemsFilter{
		TenantID:            tenantID,
		LegalEntityID:       r.URL.Query().Get("legal_entity_id"),
		CaseID:              nilIfEmpty(r.URL.Query().Get("case_id")),
		WorkflowInstanceID:  nilIfEmpty(r.URL.Query().Get("workflow_instance_id")),
		ItemType:            r.URL.Query().Get("item_type"),
		Queue:               nilIfEmpty(r.URL.Query().Get("queue")),
		AssigneePrincipalID: nilIfEmpty(r.URL.Query().Get("assignee_principal_id")),
		State:               r.URL.Query().Get("state"),
		Limit:               limit,
		Cursor:              cursor,
	}

	items, nextCursor, err := h.store.ListWorkItems(r.Context(), tenantID, filter)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "ListWorkItems")
		return
	}
	if items == nil {
		items = []*domain.WorkItem{}
	}

	type listResponse struct {
		Records    []*domain.WorkItem `json:"records"`
		NextCursor string             `json:"next_cursor,omitempty"`
		Watermark  string             `json:"watermark,omitempty"`
	}

	resp := listResponse{
		Records: items,
	}
	if nextCursor != nil {
		if encoded, err := domain.EncodePaginationCursor(nextCursor); err == nil {
			resp.NextCursor = encoded
		}
	}

	writeJSON(w, r, http.StatusOK, resp)
}

// GetWorkItem handles GET /v1/work-items/{work_item_id}.
func (h *Handler) GetWorkItem(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	workItemID := chi.URLParam(r, "work_item_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeRead(w, r, nil, principalID, correlationID, "GetWorkItem") {
		return
	}

	item, err := h.store.GetWorkItem(r.Context(), workItemID)
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "GetWorkItem")
		return
	}
	writeJSON(w, r, http.StatusOK, item)
}

type claimWorkItemRequest struct {
	AssigneePrincipalID string `json:"assignee_principal_id"`
}

func (req claimWorkItemRequest) missingField() string {
	if req.AssigneePrincipalID == "" {
		return "assignee_principal_id"
	}
	return ""
}

// ClaimWorkItem handles POST /v1/work-items/{work_item_id}/claim.
func (h *Handler) ClaimWorkItem(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	workItemID := chi.URLParam(r, "work_item_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkItemManage, correlationID, "ClaimWorkItem") {
		return
	}

	var req claimWorkItemRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": missing})
		return
	}

	expected, ok := workItemExpectedVersion(w, r)
	if !ok {
		return
	}
	item, _, err := h.store.ClaimWorkItem(r.Context(), workItemID, expected, req.AssigneePrincipalID, principalID, correlationID)
	if err != nil {
		h.writeWorkItemErr(w, r, err, correlationID, "ClaimWorkItem")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, item, item.RowVersion)
}

// ReleaseWorkItem handles POST /v1/work-items/{work_item_id}/release.
func (h *Handler) ReleaseWorkItem(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	workItemID := chi.URLParam(r, "work_item_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkItemManage, correlationID, "ReleaseWorkItem") {
		return
	}

	expected, ok := workItemExpectedVersion(w, r)
	if !ok {
		return
	}
	item, _, err := h.store.ReleaseWorkItem(r.Context(), workItemID, expected, principalID, correlationID)
	if err != nil {
		h.writeWorkItemErr(w, r, err, correlationID, "ReleaseWorkItem")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, item, item.RowVersion)
}

type completeWorkItemRequest struct {
	CompletionData map[string]any `json:"completion_data"`
}

func (req completeWorkItemRequest) missingField() string {
	return ""
}

// CompleteWorkItem handles POST /v1/work-items/{work_item_id}/complete.
func (h *Handler) CompleteWorkItem(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	workItemID := chi.URLParam(r, "work_item_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkItemComplete, correlationID, "CompleteWorkItem") {
		return
	}

	var req completeWorkItemRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}

	expected, ok := workItemExpectedVersion(w, r)
	if !ok {
		return
	}
	item, _, err := h.store.SatisfyWorkItem(r.Context(), domain.SatisfyWorkItemParams{
		WorkItemID:       workItemID,
		ExpectedVersion:  expected,
		ActorPrincipalID: principalID,
		CompletionData:   req.CompletionData,
		CorrelationID:    correlationID,
		Meta:             h.commandMeta(r, correlationID, "COMPLETE_WORK_ITEM"),
	})
	if err != nil {
		h.writeWorkItemErr(w, r, err, correlationID, "CompleteWorkItem")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, item, item.RowVersion)
}

type reassignWorkItemRequest struct {
	NewAssigneePrincipalID string `json:"new_assignee_principal_id"`
	Reason                 string `json:"reason"`
}

func (req reassignWorkItemRequest) missingField() string {
	if req.NewAssigneePrincipalID == "" {
		return "new_assignee_principal_id"
	}
	if req.Reason == "" {
		return "reason"
	}
	return ""
}

// ReassignWorkItem handles POST /v1/work-items/{work_item_id}/reassign.
func (h *Handler) ReassignWorkItem(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	workItemID := chi.URLParam(r, "work_item_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkItemManage, correlationID, "ReassignWorkItem") {
		return
	}

	var req reassignWorkItemRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": missing})
		return
	}

	expected, ok := workItemExpectedVersion(w, r)
	if !ok {
		return
	}
	item, _, err := h.store.ReassignWorkItem(r.Context(), workItemID, expected, req.NewAssigneePrincipalID, principalID, req.Reason, correlationID)
	if err != nil {
		h.writeWorkItemErr(w, r, err, correlationID, "ReassignWorkItem")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, item, item.RowVersion)
}

// CancelWorkItem handles POST /v1/work-items/{work_item_id}/cancel.
func (h *Handler) CancelWorkItem(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	workItemID := chi.URLParam(r, "work_item_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkItemManage, correlationID, "CancelWorkItem") {
		return
	}

	expected, ok := workItemExpectedVersion(w, r)
	if !ok {
		return
	}
	item, _, err := h.store.CancelWorkItem(r.Context(), workItemID, expected, principalID, correlationID)
	if err != nil {
		h.writeWorkItemErr(w, r, err, correlationID, "CancelWorkItem")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, item, item.RowVersion)
}

type escalateWorkItemRequest struct {
	Reason                 string  `json:"reason"`
	Queue                  *string `json:"queue,omitempty"`
	NewAssigneePrincipalID *string `json:"new_assignee_principal_id,omitempty"`
}

// normalise trims the fields, drops blank optionals and returns the first
// missing or invalid field.
func (req *escalateWorkItemRequest) normalise() (field, problem string) {
	req.Reason = strings.TrimSpace(req.Reason)
	trim := func(p *string) *string {
		if p == nil {
			return nil
		}
		v := strings.TrimSpace(*p)
		if v == "" {
			return nil
		}
		return &v
	}
	req.Queue = trim(req.Queue)
	req.NewAssigneePrincipalID = trim(req.NewAssigneePrincipalID)
	switch {
	case req.Reason == "":
		return "reason", "missing"
	case req.Queue == nil && req.NewAssigneePrincipalID == nil:
		return "queue", "give a new queue, a new_assignee_principal_id, or both"
	}
	return "", ""
}

// EscalateWorkItem handles POST /v1/work-items/{work_item_id}/escalate.
//
// Body: reason (required) plus queue and/or new_assignee_principal_id (at
// least one). The item moves: a new owner takes it CLAIMED, a queue move
// alone returns it UNASSIGNED to the new queue. The reassignment is recorded
// with its reason and a work_item.escalated event is emitted. Until 28 Dec
// 2026 the command only emitted the event and the item stayed where it was.
func (h *Handler) EscalateWorkItem(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	_, ok = h.requireTenant(w, r)
	if !ok {
		return
	}
	workItemID := chi.URLParam(r, "work_item_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkItemManage, correlationID, "EscalateWorkItem") {
		return
	}

	var req escalateWorkItemRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if field, problem := req.normalise(); field != "" {
		code := "invalid_field"
		if problem == "missing" {
			code = "missing_field"
		}
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": code, "field": field, "detail": problem})
		return
	}

	expected, ok := workItemExpectedVersion(w, r)
	if !ok {
		return
	}
	item, _, err := h.store.EscalateWorkItem(r.Context(), domain.EscalateWorkItemParams{
		WorkItemID:       workItemID,
		ExpectedVersion:  expected,
		Queue:            req.Queue,
		NewAssignee:      req.NewAssigneePrincipalID,
		Reason:           req.Reason,
		ActorPrincipalID: principalID,
		CorrelationID:    correlationID,
	})
	if err != nil {
		h.writeWorkItemErr(w, r, err, correlationID, "EscalateWorkItem")
		return
	}
	writeJSONWithETag(w, r, http.StatusOK, item, item.RowVersion)
}

type bulkCompleteWorkItemsRequest struct {
	WorkItemIDs []string `json:"work_item_ids"`
}

func (req bulkCompleteWorkItemsRequest) missingField() string {
	if len(req.WorkItemIDs) == 0 {
		return "work_item_ids"
	}
	return ""
}

// BulkCompleteWorkItems handles POST /v1/work-items/bulk-complete.
func (h *Handler) BulkCompleteWorkItems(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	if !h.authorizeLifecycle(w, r, nil, principalID, actionWorkItemComplete, correlationID, "BulkCompleteWorkItems") {
		return
	}

	var req bulkCompleteWorkItemsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_json", "message": err.Error()})
		return
	}
	if missing := req.missingField(); missing != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "missing_field", "field": missing})
		return
	}

	items, results, err := h.store.BulkCompleteWorkItems(r.Context(), domain.BulkCompleteWorkItemsParams{
		TenantID:         tenantID,
		WorkItemIDs:      req.WorkItemIDs,
		ActorPrincipalID: principalID,
		CorrelationID:    correlationID,
		Meta:             h.commandMeta(r, correlationID, "BULK_COMPLETE"),
	})
	if err != nil {
		writeStoreErr(w, r, h.log, err, correlationID, "BulkCompleteWorkItems")
		return
	}

	type bulkResponse struct {
		Items   []*domain.WorkItem       `json:"items"`
		Results []*domain.WorkItemResult `json:"results"`
	}

	resp := bulkResponse{
		Items:   items,
		Results: results,
	}
	writeJSON(w, r, http.StatusOK, resp)
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nilIfBool(s string) *bool {
	if s == "" {
		return nil
	}
	b := s == "true"
	return &b
}

// workItemExpectedVersion reads the If-Match a work item command carries
// ("v<n>", as GET answers it, or a bare n). Absent, the command is
// unconditional (0); present, the store refuses it unless the item is still
// at that version (R-001 9: claim and completion reject stale tokens). Until
// 28 Dec 2026 every work item command passed 0, so If-Match was ignored.
func workItemExpectedVersion(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		return 0, true
	}
	raw = strings.TrimPrefix(strings.Trim(strings.TrimPrefix(raw, "W/"), `"`), "v")
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_if_match", "message": `If-Match must be the work item's ETag ("v<row_version>")`})
		return 0, false
	}
	return n, true
}

// writeWorkItemErr maps the work item refusals; anything else is writeStoreErr.
func (h *Handler) writeWorkItemErr(w http.ResponseWriter, r *http.Request, err error, correlationID, op string) {
	switch {
	case errors.Is(err, domain.ErrConcurrencyConflict):
		writeError(w, r, http.StatusPreconditionFailed, "precondition_failed", "the work item changed since you read it: reload and try again", correlationID, nil)
	case errors.Is(err, domain.ErrWorkItemCompletionIncomplete):
		writeError(w, r, http.StatusBadRequest, "completion_incomplete", err.Error(), correlationID, map[string]any{"field": "completion_data"})
	case errors.Is(err, domain.ErrNotWorkItemAssignee):
		writeError(w, r, http.StatusForbidden, "not_work_item_assignee", err.Error(), correlationID, nil)
	case errors.Is(err, domain.ErrWorkItemNotBulkSafe):
		writeError(w, r, http.StatusConflict, "work_item_not_bulk_safe", err.Error(), correlationID, nil)
	default:
		writeStoreErr(w, r, h.log, err, correlationID, op)
	}
}
