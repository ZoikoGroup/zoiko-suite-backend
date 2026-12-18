package handler

// LEG-12 licence evaluation (migration 000020).
//
//	POST /v1/licence-evaluations        ask jurisdiction-rules-svc licences:evaluate and record the answer     (OBLIGATION_CLOCK_CREATE on the entity)
//	GET  /v1/licence-evaluations        list an entity's evaluations (legal_entity_id required)                (OBLIGATION_READ on the entity)
//	GET  /v1/licence-evaluations/{id}   one evaluation                                                         (OBLIGATION_READ on its entity)
//
// No route sends a validity date: dates exist only as the answer of jurisdiction-rules-svc. The renewal offset is
// NEGATIVE (renewal_window_opens minus valid_until) and is derived from that answer, never configured here.
// Without a configured connector the route answers 503 licence_connector_not_configured and invents nothing.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/authz"
	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/jurisdiction"
	"zoiko.io/obligations-svc/internal/store"
)

// LicenceStore is the licence-evaluation persistence the routes need.
type LicenceStore interface {
	FindLicenceEvaluationByKey(ctx context.Context, tenantID, key, requestHash string) (*domain.LicenceEvaluation, error)
	RecordLicenceEvaluation(ctx context.Context, tenantID string, p domain.RecordLicenceParams) (*domain.LicenceEvaluation, bool, error)
	GetLicenceEvaluation(ctx context.Context, tenantID, id string) (*domain.LicenceEvaluation, error)
	ListLicenceEvaluations(ctx context.Context, tenantID, legalEntityID, licenceCode string, limit int) ([]*domain.LicenceEvaluation, error)
}

type licenceDeps struct {
	store     LicenceStore
	evaluator jurisdiction.LicenceEvaluator
}

// WithLicenceEvaluations enables the licence-evaluation routes. A nil evaluator is the NOT_CONFIGURED connector.
func (h *Handler) WithLicenceEvaluations(s LicenceStore, ev jurisdiction.LicenceEvaluator) *Handler {
	if ev == nil {
		ev = jurisdiction.UnconfiguredLicenceEvaluator{}
	}
	h.licences = &licenceDeps{store: s, evaluator: ev}
	return h
}

func registerLicenceRoutes(r chi.Router, h *Handler) {
	r.Post("/v1/licence-evaluations", h.CreateLicenceEvaluation)
	r.Get("/v1/licence-evaluations", h.ListLicenceEvaluations)
	r.Get("/v1/licence-evaluations/{evaluation_id}", h.GetLicenceEvaluation)
}

func (h *Handler) licencesReady(w http.ResponseWriter, r *http.Request) bool {
	if h.licences == nil || h.licences.store == nil {
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "licence_evaluations_unavailable"})
		return false
	}
	return true
}

// CreateLicenceEvaluation handles POST /v1/licence-evaluations.
func (h *Handler) CreateLicenceEvaluation(w http.ResponseWriter, r *http.Request) {
	if !h.licencesReady(w, r) {
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenant, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	key, ok := h.requireIdempotencyKey(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		writeJSON(w, r, http.StatusRequestEntityTooLarge, map[string]string{"error": "request_too_large"})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	var req domain.CreateLicenceEvaluationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if field, why := req.Validate(); field != "" {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": field, "detail": why})
		return
	}
	if _, err := uuid.Parse(req.LegalEntityID); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "legal_entity_id"})
		return
	}
	if req.ObligationID != "" {
		if _, err := uuid.Parse(req.ObligationID); err != nil {
			writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "obligation_id"})
			return
		}
	}
	if !h.authorize(w, r, principal, req.LegalEntityID, authz.ActionClockCreate) {
		return
	}
	if req.ObligationID != "" {
		o, err := h.store.FindObligationByID(r.Context(), req.ObligationID)
		if err != nil {
			h.writeStoreErr(w, r, "CreateLicenceEvaluation: obligation lookup failed", err)
			return
		}
		if o.LegalEntityID != req.LegalEntityID {
			writeJSON(w, r, http.StatusUnprocessableEntity, map[string]string{"error": "obligation_entity_mismatch",
				"detail": "the obligation belongs to a different legal entity"})
			return
		}
	}
	hash := store.LicenceRequestHash(raw)
	if prior, err := h.licences.store.FindLicenceEvaluationByKey(r.Context(), tenant, key, hash); err != nil {
		h.writeLicenceErr(w, r, "CreateLicenceEvaluation: replay lookup failed", err)
		return
	} else if prior != nil {
		writeJSON(w, r, http.StatusOK, prior)
		return
	}

	up := jurisdiction.LicenceRequest{Jurisdiction: req.Jurisdiction, LicenceCode: req.LicenceCode, IssueDate: req.IssueDate,
		ExpiryDate: req.ExpiryDate, AsOf: req.AsOf, PackRef: req.PackRef, PackVersion: req.PackVersion}
	ans, err := h.licences.evaluator.EvaluateLicence(r.Context(), up, "obligations-licence:"+key)
	if err != nil {
		h.writeLicenceErr(w, r, "CreateLicenceEvaluation: licence evaluation failed", err)
		return
	}
	renewal, grace, err := ans.Offsets()
	if err != nil {
		h.log.Error("licence answer refused", zap.Error(err))
		writeJSON(w, r, http.StatusBadGateway, map[string]string{"error": "licence_answer_inconsistent", "detail": err.Error()})
		return
	}
	expiry := ""
	if req.ExpiryDate != nil {
		expiry = *req.ExpiryDate
	}
	rec, created, err := h.licences.store.RecordLicenceEvaluation(r.Context(), tenant, domain.RecordLicenceParams{
		LegalEntityID: req.LegalEntityID, ObligationID: req.ObligationID, JurisdictionCode: req.Jurisdiction, LicenceCode: req.LicenceCode,
		IssueDate: req.IssueDate, StatedExpiryDate: expiry, AsOf: req.AsOf, Answer: *ans, RenewalOffsetDays: renewal, GraceOffsetDays: grace,
		Request: json.RawMessage(raw), IdempotencyKey: key, RequestHash: hash, CorrelationID: correlationOf(r), Actor: principal})
	if err != nil {
		h.writeLicenceErr(w, r, "CreateLicenceEvaluation: record failed", err)
		return
	}
	status := http.StatusCreated
	switch {
	case !created:
		status = http.StatusOK
	case rec.Outcome != domain.LicenceOutcomeEvaluated:
		// recorded as a visible gap; no validity window exists
		status = http.StatusUnprocessableEntity
	}
	if created && status == http.StatusCreated {
		w.Header().Set("Location", "/v1/licence-evaluations/"+rec.EvaluationID)
	}
	writeJSON(w, r, status, rec)
}

func (h *Handler) writeLicenceErr(w http.ResponseWriter, r *http.Request, what string, err error) {
	switch {
	case errors.Is(err, domain.ErrLicenceEvaluatorNotConfigured):
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "licence_connector_not_configured",
			"detail": "no jurisdiction-rules-svc connection is configured for licence evaluation; nothing was evaluated"})
	case errors.Is(err, domain.ErrAuthorizationDenied):
		writeJSON(w, r, http.StatusForbidden, map[string]string{"error": "licence_evaluation_forbidden",
			"detail": "jurisdiction-rules-svc refused the evaluation for this principal (LICENCE_EVALUATE)"})
	case errors.Is(err, domain.ErrInvalidField):
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_facts", "detail": err.Error()})
	case errors.Is(err, store.ErrLicenceKeyConflict), errors.Is(err, domain.ErrConflict):
		writeJSON(w, r, http.StatusConflict, map[string]string{"error": "idempotency_key_conflict", "detail": err.Error()})
	case errors.Is(err, domain.ErrRulePackNotCertified):
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "rule_pack_not_certified",
			"detail": "jurisdiction-rules-svc could not verify the released pack the licence rule comes from; no validity window is certified"})
	case errors.Is(err, domain.ErrJurisdictionServiceUnavailable):
		h.log.Error(what+"; failing closed", zap.Error(err))
		writeJSON(w, r, http.StatusServiceUnavailable, map[string]string{"error": "jurisdiction_service_unavailable"})
	case errors.Is(err, domain.ErrLicenceEvaluationNotFound):
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "licence_evaluation_not_found"})
	default:
		h.writeStoreErr(w, r, what, err)
	}
}

// GetLicenceEvaluation handles GET /v1/licence-evaluations/{evaluation_id}.
func (h *Handler) GetLicenceEvaluation(w http.ResponseWriter, r *http.Request) {
	if !h.licencesReady(w, r) {
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenant, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "evaluation_id")
	if _, err := uuid.Parse(id); err != nil {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "licence_evaluation_not_found"})
		return
	}
	e, err := h.licences.store.GetLicenceEvaluation(r.Context(), tenant, id)
	if err != nil {
		h.writeLicenceErr(w, r, "GetLicenceEvaluation failed", err)
		return
	}
	if !h.authorize(w, r, principal, e.LegalEntityID, authz.ActionObligationRead) {
		return
	}
	writeJSON(w, r, http.StatusOK, e)
}

// ListLicenceEvaluations handles GET /v1/licence-evaluations?legal_entity_id=&licence_code=&limit=.
func (h *Handler) ListLicenceEvaluations(w http.ResponseWriter, r *http.Request) {
	if !h.licencesReady(w, r) {
		return
	}
	principal, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenant, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	entity := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if _, err := uuid.Parse(entity); err != nil {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_field", "field": "legal_entity_id", "detail": "legal_entity_id is required"})
		return
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}
	if offset != 0 {
		writeJSON(w, r, http.StatusBadRequest, map[string]string{"error": "invalid_offset", "detail": "licence evaluations list by limit only"})
		return
	}
	if !h.authorize(w, r, principal, entity, authz.ActionObligationRead) {
		return
	}
	out, err := h.licences.store.ListLicenceEvaluations(r.Context(), tenant, entity, r.URL.Query().Get("licence_code"), limit)
	if err != nil {
		h.writeLicenceErr(w, r, "ListLicenceEvaluations failed", err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"items": out})
}
