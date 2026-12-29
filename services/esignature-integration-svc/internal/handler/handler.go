package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/esignature-integration-svc/internal/approval"
	"zoiko.io/esignature-integration-svc/internal/authz"
	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/events"
	"zoiko.io/esignature-integration-svc/internal/middleware"
	"zoiko.io/esignature-integration-svc/internal/provider"
	"zoiko.io/esignature-integration-svc/internal/store"
)

const (
	ENVELOPE_CREATE        = "ENVELOPE_CREATE"
	ENVELOPE_STATUS_UPDATE = "ENVELOPE_STATUS_UPDATE"
)

type Handler struct {
	store     store.Store
	publisher events.Publisher
	authz     *authz.Client
	logger    *zap.Logger
	// providers holds the real e-signature adapters. nil or empty means no
	// provider is configured, and every provider-asserted operation fails
	// closed with 503 (see internal/provider).
	providers *provider.Registry
	// gov, when set, brackets every provider call with a recorded attempt so a timeout
	// is PENDING_UNKNOWN on the original envelope rather than a lost failure.
	gov      store.GovernanceStore
	approval *approval.Client
}

func New(st store.Store, pub events.Publisher, az *authz.Client, logger *zap.Logger) *Handler {
	return &Handler{store: st, publisher: pub, authz: az, logger: logger}
}

// WithProviders sets the provider registry. Without it the handler is fail-closed.
func (h *Handler) WithProviders(reg *provider.Registry) *Handler {
	h.providers = reg
	return h
}

// WithGovernance enables attempt-bracketed sending and approval checks.
func (h *Handler) WithGovernance(g store.GovernanceStore, a *approval.Client) *Handler {
	h.gov, h.approval = g, a
	return h
}

// providerAsserted lists the envelope statuses only a provider can make true.
// VOIDED is the one status this service may decide on its own.
var providerAsserted = map[string]bool{
	domain.EnvelopeSent:      true,
	domain.EnvelopeDelivered: true,
	domain.EnvelopeSigned:    true,
}

// statusRank orders the provider-asserted statuses: a provider that reports
// SIGNED also vouches for DELIVERED and SENT. DECLINED/VOIDED rank 0, so they
// vouch for none of them.
var statusRank = map[string]int{
	domain.EnvelopeSent:      1,
	domain.EnvelopeDelivered: 2,
	domain.EnvelopeSigned:    3,
}

var settableStatus = map[string]bool{
	domain.EnvelopeSent:      true,
	domain.EnvelopeDelivered: true,
	domain.EnvelopeSigned:    true,
	domain.EnvelopeVoided:    true,
}

func writeProviderNotConfigured(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error":   "esignature_provider_not_configured",
		"message": "no e-signature provider adapter is configured for this deployment; nothing was sent and no provider state was recorded",
	})
}

func RegisterRoutes(r chi.Router, h *Handler) {
	// Flat patterns, not r.Route sub-routers: RegisterOrchestrationRoutes adds
	// more /v1/esignature/envelopes/{id}/... routes, and two chi sub-routers
	// mounted on overlapping prefixes shadow each other (the more specific
	// mount 404'd GET /envelopes/{id} and POST /envelopes/{id}/status).
	r.Post("/v1/esignature/envelopes", h.CreateEnvelope)
	r.Get("/v1/esignature/envelopes", h.ListEnvelopes)
	r.Get("/v1/esignature/envelopes/{id}", h.GetByID)
	r.With(ExpectedVersion).Post("/v1/esignature/envelopes/{id}/status", h.UpdateStatus)
	r.With(ExpectedVersion).Patch("/v1/esignature/envelopes/{id}/status", h.UpdateStatus)
}

func (h *Handler) CreateEnvelope(w http.ResponseWriter, r *http.Request) {
	tenantID := middleware.GetTenantID(r.Context())

	var req domain.CreateEnvelopeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.LegalEntityID == "" || req.DocumentTitle == "" || req.SignerEmail == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id, document_title, and signer_email are required")
		return
	}

	hash, err := domain.NormalizeDocumentHash(req.DocumentHash)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.DocumentHash = hash
	if hash != "" && req.DocumentVaultID == "" {
		writeError(w, http.StatusBadRequest, "document_hash requires document_vault_id")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, ENVELOPE_CREATE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// With governance enabled an envelope is only ever sent through POST .../send, which requires every
	// signer to have validated signing authority. Creating and sending in one call would skip that check,
	// so it is refused here (the route stays registered so callers get this explicit answer, not a 404).
	if !req.Draft && h.gov != nil {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "immediate_send_not_permitted",
			"message": "creating and sending an envelope in one call is not permitted: create a draft (draft=true), add the signers, " +
				"validate each signer's authority, then send it with POST /v1/esignature/envelopes/{id}/send",
		})
		return
	}

	// A draft is stored PENDING and sent later with SendEnvelope, once the signer set
	// has been built and checked. It never contacts a provider.
	if req.Draft {
		if h.gov == nil {
			writeError(w, http.StatusNotImplemented, "draft envelopes are not enabled on this deployment")
			return
		}
		name := strings.ToUpper(strings.TrimSpace(req.Provider))
		if name == "" {
			writeError(w, http.StatusBadRequest, "provider is required")
			return
		}
		draft := &domain.SignatureEnvelope{
			TenantID: tenantID, LegalEntityID: req.LegalEntityID, Provider: name, DocumentTitle: req.DocumentTitle,
			SignerEmail: req.SignerEmail, SignerName: req.SignerName, Status: domain.EnvelopePending,
			ContractID: req.ContractID, DocumentVaultID: req.DocumentVaultID, DocumentHash: req.DocumentHash,
		}
		if err := h.createEnvelope(r, draft, principalID); err != nil {
			h.logger.Error("failed to create envelope", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "failed to create envelope")
			return
		}
		_ = h.gov.Audit(r.Context(), draft.EnvelopeID, "ENVELOPE_CREATED", principalID, map[string]interface{}{"draft": true})
		writeJSON(w, http.StatusCreated, draft)
		return
	}

	// Resolve the provider BEFORE anything is persisted: with none configured
	// the request is refused outright instead of recording an envelope as
	// SENT that no provider ever received (the previous behaviour).
	adapter, err := h.providers.Resolve(req.Provider)
	if err != nil {
		writeProviderNotConfigured(w)
		return
	}

	// Durable record first (PENDING), then the provider call, then SENT with
	// the provider's own reference (ZS-SVC-S-001 §7.5: store the provider
	// transaction id before assuming success).
	env := &domain.SignatureEnvelope{
		TenantID:      tenantID,
		LegalEntityID: req.LegalEntityID,
		Provider:      adapter.Name(),
		DocumentTitle: req.DocumentTitle,
		SignerEmail:   req.SignerEmail,
		SignerName:    req.SignerName,
		Status:        domain.EnvelopePending,

		ContractID:      req.ContractID,
		DocumentVaultID: req.DocumentVaultID,
		DocumentHash:    req.DocumentHash,
	}

	var ap *domain.ApprovalCheck
	if h.gov != nil && req.ContractID != "" {
		chk := h.approval.CheckContract(r.Context(), tenantID, principalID, req.LegalEntityID, req.ContractID)
		if chk.Status == domain.ApprovalRejected {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "contract_not_approved", "message": chk.Detail})
			return
		}
		ap = &chk
	}

	if h.gov != nil {
		err = h.createEnvelope(r, env, principalID)
	} else {
		err = h.store.CreateEnvelope(r.Context(), env)
	}
	if err != nil {
		h.logger.Error("failed to create envelope", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to create envelope")
		return
	}

	if h.gov != nil {
		_ = h.gov.Audit(r.Context(), env.EnvelopeID, "ENVELOPE_CREATED", principalID, map[string]interface{}{"draft": false})
		out, err := runSend(r.Context(), h.gov, h.publisher, adapter, env.EnvelopeID, principalID, tenantID, r.Header.Get("X-Correlation-ID"), ap)
		if err != nil {
			h.logger.Error("governed send failed", zap.String("envelope_id", env.EnvelopeID), zap.Error(err))
			writeError(w, http.StatusInternalServerError, "envelope created but the send could not be recorded")
			return
		}
		switch out.Result {
		case domain.AttemptSucceeded:
			// runSend wrote the sent event with the attempt result.
			writeJSON(w, http.StatusCreated, out.Envelope)
		case domain.AttemptUnknown:
			writeJSON(w, http.StatusBadGateway, map[string]interface{}{
				"error": "provider_outcome_unknown", "envelope_id": out.Envelope.EnvelopeID, "status": out.Envelope.Status,
			})
		default:
			writeJSON(w, http.StatusBadGateway, map[string]interface{}{
				"error": "provider_send_failed", "envelope_id": out.Envelope.EnvelopeID, "status": out.Envelope.Status,
			})
		}
		return
	}

	res, err := adapter.Send(r.Context(), provider.SendRequest{
		TenantID: tenantID, EnvelopeID: env.EnvelopeID, DocumentTitle: env.DocumentTitle,
		SignerEmail: env.SignerEmail, SignerName: env.SignerName,
	})
	if err != nil || res.ExternalRef == "" {
		// The envelope stays PENDING; the outcome at the provider is not
		// claimed either way.
		h.logger.Error("provider send failed", zap.String("envelope_id", env.EnvelopeID), zap.Error(err))
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{
			"error": "provider_send_failed", "envelope_id": env.EnvelopeID, "status": env.Status,
		})
		return
	}
	sentCtx, sentIntent := events.WithIntent(r.Context(), func(res any) []events.PublishParams {
		e := res.(*domain.SignatureEnvelope)
		return []events.PublishParams{envEvent("esignature.envelope.sent", e, tenantID, principalID, r.Header.Get("X-Correlation-ID"), e)}
	})
	sent, err := h.store.UpdateEnvelopeStatus(sentCtx, env.EnvelopeID, &domain.UpdateStatusRequest{
		Status: domain.EnvelopeSent, ExternalRef: res.ExternalRef,
	})
	if err != nil {
		h.logger.Error("failed to record provider reference", zap.String("envelope_id", env.EnvelopeID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "envelope sent but provider reference could not be recorded")
		return
	}
	env = sent
	settle(r.Context(), h.publisher, sentIntent, env)
	writeJSON(w, http.StatusCreated, env)
}

func (h *Handler) GetByID(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	env, err := h.store.GetEnvelopeByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrEnvelopeNotFound) {
			writeError(w, http.StatusNotFound, "envelope not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get envelope")
		return
	}
	writeJSON(w, http.StatusOK, env)
}

func (h *Handler) ListEnvelopes(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	var envelopes []domain.SignatureEnvelope
	var err error
	if contractID := r.URL.Query().Get("contract_id"); contractID != "" {
		envelopes, err = h.store.ListEnvelopesByContract(r.Context(), contractID)
		if err == nil && legalEntityID != "" {
			kept := envelopes[:0]
			for _, e := range envelopes {
				if e.LegalEntityID == legalEntityID {
					kept = append(kept, e)
				}
			}
			envelopes = kept
		}
	} else {
		envelopes, err = h.store.ListEnvelopes(r.Context(), legalEntityID)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list envelopes")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"envelopes": envelopes, "total": len(envelopes)})
}

func (h *Handler) UpdateStatus(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenantID := middleware.GetTenantID(r.Context())

	var req domain.UpdateStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Status == "" {
		writeError(w, http.StatusBadRequest, "status is required")
		return
	}
	if !settableStatus[req.Status] {
		writeError(w, http.StatusBadRequest, "status must be one of SENT, DELIVERED, SIGNED, VOIDED")
		return
	}

	existing, err := h.store.GetEnvelopeByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrEnvelopeNotFound) {
			writeError(w, http.StatusNotFound, "envelope not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to get envelope")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, ENVELOPE_STATUS_UPDATE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// SENT/DELIVERED/SIGNED are facts about the provider. With no adapter
	// for this envelope's provider there is nothing that could have produced
	// them, so recording one would be fabricated.
	if providerAsserted[req.Status] {
		adapter, err := h.providers.Resolve(existing.Provider)
		if err != nil {
			writeProviderNotConfigured(w)
			return
		}
		// An adapter being configured does not make a caller's claim true:
		// where the provider can be asked, the claim must match what it
		// reports, and the provider reference is never replaced by the caller.
		if checker, ok := adapter.(provider.StatusChecker); ok {
			actual, err := checker.Status(r.Context(), existing.ExternalRef)
			if err != nil {
				h.logger.Warn("provider status check failed", zap.String("envelope_id", id), zap.Error(err))
				writeJSON(w, http.StatusBadGateway, map[string]interface{}{
					"error": "provider_status_unavailable", "envelope_id": id,
				})
				return
			}
			if statusRank[actual] < statusRank[req.Status] {
				writeJSON(w, http.StatusConflict, map[string]interface{}{
					"error": "provider_status_mismatch", "requested": req.Status, "provider_status": actual,
				})
				return
			}
			req.ExternalRef = existing.ExternalRef
		}
	}

	// A PENDING envelope has not been sent. Moving it to SENT (or on) by hand would skip the signer
	// authority check that POST .../send enforces.
	if h.gov != nil && providerAsserted[req.Status] && existing.Status == domain.EnvelopePending {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "status_send_not_permitted",
			"message": "a PENDING envelope cannot be moved to " + req.Status + " by a status update: validate every signer's authority " +
				"and send it with POST /v1/esignature/envelopes/{id}/send",
		})
		return
	}

	updCtx, updIntent := events.WithIntent(r.Context(), func(res any) []events.PublishParams {
		e := res.(*domain.SignatureEnvelope)
		return []events.PublishParams{envEvent("esignature.envelope."+req.Status, e, tenantID, principalID, r.Header.Get("X-Correlation-ID"), e)}
	})
	env, err := h.store.UpdateEnvelopeStatus(updCtx, id, &req)
	if err != nil {
		if errors.Is(err, domain.ErrEnvelopeNotFound) {
			writeError(w, http.StatusNotFound, "envelope not found")
			return
		}
		if writeVersionConflict(w, err) {
			return
		}
		if errors.Is(err, domain.ErrInvalidEnvelopeTransition) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update envelope status")
		return
	}

	settle(r.Context(), h.publisher, updIntent, env)
	writeJSON(w, http.StatusOK, env)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// requirePrincipal reads the caller's identity from X-Principal-Id, set by
// the gateway after identity verification. A request with no resolved
// principal never passed identity verification — fail closed with 401.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	return principalID, true
}

// writeAuthzErr maps an authz.CheckAllowed error to the appropriate HTTP
// response. Denial is 403; any other error (including authorization-svc
// being unreachable) is 503 — fail closed, never allow silently.
func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, authz.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "authorization denied")
		return
	}
	h.logger.Error("authorization check failed", zap.Error(err))
	writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
}

// createEnvelope stores env and announces it (esignature.envelope.created); a Postgres store writes the event to the
// outbox in the same transaction as the insert.
func (h *Handler) createEnvelope(r *http.Request, env *domain.SignatureEnvelope, principalID string) error {
	ctx, in := events.WithIntent(r.Context(), func(res any) []events.PublishParams {
		e := res.(*domain.SignatureEnvelope)
		return []events.PublishParams{envEvent(eventEnvelopeCreated, e, e.TenantID, principalID, r.Header.Get("X-Correlation-ID"), e)}
	})
	if err := h.store.CreateEnvelope(ctx, env); err != nil {
		return err
	}
	settle(r.Context(), h.publisher, in, env)
	return nil
}
