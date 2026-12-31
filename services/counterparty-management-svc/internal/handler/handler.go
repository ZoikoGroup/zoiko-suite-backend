package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/counterparty-management-svc/internal/authz"
	"zoiko.io/counterparty-management-svc/internal/domain"
	"zoiko.io/counterparty-management-svc/internal/events"
	"zoiko.io/counterparty-management-svc/internal/middleware"
	"zoiko.io/counterparty-management-svc/internal/store"
)

// AuthZClient is the authorization-svc contract required by the handler. It
// fails closed: any non-nil error means the write must be refused.
type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

const (
	actionCounterpartyCreate         = "COUNTERPARTY_CREATE"
	actionCounterpartyUpdate         = "COUNTERPARTY_UPDATE"
	actionCounterpartyComplianceEdit = "COUNTERPARTY_COMPLIANCE_UPDATE"
)

type Handler struct {
	store     store.Store
	publisher events.Publisher
	authz     AuthZClient
	logger    *zap.Logger
}

func New(st store.Store, pub events.Publisher, az AuthZClient, logger *zap.Logger) *Handler {
	return &Handler{store: st, publisher: pub, authz: az, logger: logger}
}

// requirePrincipal extracts the calling principal from the X-Principal-Id
// header. If missing, it writes a 401 and returns ok=false.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "missing X-Principal-Id header")
		return "", false
	}
	return principalID, true
}

// writeAuthzErr fails closed: an explicit denial is a 403, anything else
// (including authz-svc being unreachable) is a 503.
func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, authz.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "not authorized to perform this action")
		return
	}
	writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/counterparties", func(r chi.Router) {
		r.Post("/", h.CreateCounterparty)
		r.Get("/", h.ListCounterparties)
		r.Get("/{id}", h.GetCounterparty)
		r.Put("/{id}", h.UpdateCounterparty)
		r.Post("/{id}/compliance", h.UpdateComplianceStatus)
	})
}

func (h *Handler) CreateCounterparty(w http.ResponseWriter, r *http.Request) {
	tenantID := middleware.GetTenantID(r.Context())

	var req domain.CreateCounterpartyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Name == "" || req.CounterpartyType == "" || req.JurisdictionID == "" {
		writeError(w, http.StatusBadRequest, "name, counterparty_type, and jurisdiction_id are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	// Attribution is pinned to the authenticated caller. created_by used to be
	// stored verbatim from the request body — inconsistent with the
	// requireSelfAttribution pattern established in board-resolutions-svc and
	// the SoD fix applied to corporate-actions-svc.
	if req.CreatedBy != "" && req.CreatedBy != principalID {
		writeError(w, http.StatusBadRequest, "created_by must match the authenticated principal (X-Principal-Id)")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionCounterpartyCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	c := &domain.Counterparty{
		TenantID:           tenantID,
		LegalEntityID:      req.LegalEntityID,
		Name:               req.Name,
		CounterpartyType:   req.CounterpartyType,
		RegistrationNumber: req.RegistrationNumber,
		TaxID:              req.TaxID,
		JurisdictionID:     req.JurisdictionID,
		RiskCategory:       req.RiskCategory,
		ContactEmail:       req.ContactEmail,
		Phone:              req.Phone,
		Address:            req.Address,
		EffectiveFrom:      req.EffectiveFrom,
		CreatedBy:          principalID, // always the authenticated caller, never the body value
	}

	if err := h.store.CreateCounterparty(r.Context(), c); err != nil {
		h.logger.Error("create counterparty failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to create counterparty")
		return
	}

	_ = h.publisher.Publish(r.Context(), events.PublishParams{
		EventType: "counterparty.created", CounterpartyID: c.CounterpartyID, TenantID: tenantID,
		LegalEntityID: c.LegalEntityID, Jurisdiction: c.JurisdictionID, ActorID: principalID,
		CorrelationID: r.Header.Get("X-Correlation-ID"), Payload: c,
	})
	writeJSON(w, http.StatusCreated, c)
}

func (h *Handler) GetCounterparty(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	// Read routes require a principal — previously unguarded.
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	c, err := h.store.GetCounterparty(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrCounterpartyNotFound) {
			writeError(w, http.StatusNotFound, "counterparty not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get counterparty")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *Handler) ListCounterparties(w http.ResponseWriter, r *http.Request) {
	// Read routes require a principal — previously unguarded.
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	counterpartyType := r.URL.Query().Get("counterparty_type")
	status := r.URL.Query().Get("status")
	counterparties, err := h.store.ListCounterparties(r.Context(), legalEntityID, counterpartyType, status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list counterparties")
		return
	}
	if counterparties == nil {
		counterparties = []domain.Counterparty{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"counterparties": counterparties, "total": len(counterparties)})
}

func (h *Handler) UpdateCounterparty(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenantID := middleware.GetTenantID(r.Context())

	existing, err := h.store.GetCounterparty(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrCounterpartyNotFound) {
			writeError(w, http.StatusNotFound, "counterparty not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch counterparty")
		return
	}

	var req domain.UpdateCounterpartyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCounterpartyUpdate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// Terminal state guard: TERMINATED counterparties are immutable.
	if existing.Status == domain.StatusTerminated {
		writeError(w, http.StatusConflict, "cannot update a terminated counterparty")
		return
	}

	if req.Name != "" {
		existing.Name = req.Name
	}
	if req.CounterpartyType != "" {
		existing.CounterpartyType = req.CounterpartyType
	}
	if req.RegistrationNumber != "" {
		existing.RegistrationNumber = req.RegistrationNumber
	}
	if req.TaxID != "" {
		existing.TaxID = req.TaxID
	}
	if req.JurisdictionID != "" {
		existing.JurisdictionID = req.JurisdictionID
	}
	if req.RiskCategory != "" {
		existing.RiskCategory = req.RiskCategory
	}
	if req.Status != "" {
		if req.Status == domain.StatusTerminated {
			writeError(w, http.StatusBadRequest, "status cannot be set to TERMINATED via update")
			return
		}
		existing.Status = req.Status
	}
	if req.ContactEmail != "" {
		existing.ContactEmail = req.ContactEmail
	}
	if req.Phone != "" {
		existing.Phone = req.Phone
	}
	if req.Address != "" {
		existing.Address = req.Address
	}
	if req.EffectiveTo != nil {
		existing.EffectiveTo = req.EffectiveTo
	}

	if err := h.store.UpdateCounterparty(ctx, existing); err != nil {
		var vc *domain.VersionConflictError
		if errors.As(err, &vc) {
			writeVersionConflict(w, vc)
			return
		}
		if errors.Is(err, domain.ErrCounterpartyNotFound) {
			writeError(w, http.StatusNotFound, "counterparty not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update counterparty")
		return
	}

	_ = h.publisher.Publish(r.Context(), events.PublishParams{
		EventType: "counterparty.updated", CounterpartyID: id, TenantID: tenantID,
		LegalEntityID: existing.LegalEntityID, Jurisdiction: existing.JurisdictionID, ActorID: principalID,
		CorrelationID: r.Header.Get("X-Correlation-ID"), Payload: existing,
	})
	writeJSON(w, http.StatusOK, existing)
}

func (h *Handler) UpdateComplianceStatus(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenantID := middleware.GetTenantID(r.Context())

	var req domain.UpdateComplianceStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ComplianceStatus == "" {
		writeError(w, http.StatusBadRequest, "compliance_status is required")
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}

	existing, err := h.store.GetCounterparty(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrCounterpartyNotFound) {
			writeError(w, http.StatusNotFound, "counterparty not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to fetch counterparty")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCounterpartyComplianceEdit); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	c, err := h.store.UpdateComplianceStatus(ctx, id, req.ComplianceStatus)
	if err != nil {
		var vc *domain.VersionConflictError
		if errors.As(err, &vc) {
			writeVersionConflict(w, vc)
			return
		}
		if errors.Is(err, domain.ErrCounterpartyNotFound) {
			writeError(w, http.StatusNotFound, "counterparty not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update compliance status")
		return
	}

	_ = h.publisher.Publish(r.Context(), events.PublishParams{
		EventType: "counterparty.compliance_updated", CounterpartyID: id, TenantID: tenantID,
		LegalEntityID: c.LegalEntityID, Jurisdiction: c.JurisdictionID, ActorID: principalID,
		CorrelationID: r.Header.Get("X-Correlation-ID"), Payload: c,
	})
	writeJSON(w, http.StatusOK, c)
}

// expectedVersion resolves the optimistic-concurrency guard (optional unless REQUIRE_EXPECTED_VERSION is on) from the request body value and the
// X-Expected-Version header. Absent: the context is returned unchanged and behaviour is exactly as before. Malformed:
// 400. The store compares it with the row_version under the row lock.
func expectedVersion(w http.ResponseWriter, r *http.Request, body *int64) (context.Context, bool) {
	v, ok, err := domain.ResolveExpectedVersion(body, r.Header.Get("X-Expected-Version"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if !ok {
		if domain.RequireExpectedVersion() {
			writeJSON(w, http.StatusPreconditionRequired, map[string]interface{}{
				"error": "expected_version_required", "code": "expected_version_required",
				"message": "expected_version (body) or X-Expected-Version (header) is required on this command; read the record's row_version first",
			})
			return nil, false
		}
		return r.Context(), true
	}
	return domain.WithExpectedVersion(r.Context(), v), true
}

// writeVersionConflict answers 409 with the stable code and the current row_version.
func writeVersionConflict(w http.ResponseWriter, vc *domain.VersionConflictError) {
	writeJSON(w, http.StatusConflict, map[string]interface{}{
		"error": "version_conflict", "code": "version_conflict", "message": vc.Error(),
		"expected_version": vc.Expected, "row_version": vc.Current,
	})
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
