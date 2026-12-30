// BNK-02's own HTTP surface — consent/token/health lifecycle for bank
// connections, added to this service's existing /v1/banking routes.
package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/clients"
	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

const (
	BANKING_CONNECTION_MANAGE = "BANKING_CONNECTION_MANAGE"
	BANKING_CONNECTION_REVOKE = "BANKING_CONNECTION_REVOKE"
)

// BNK02Handler embeds *Handler — same "separate registration function"
// pattern used for every other capability added to an existing service
// in this build — so its extra dependencies (the two narrow clients)
// don't leak into the original Handler's constructor signature.
type BNK02Handler struct {
	*Handler
	bnk02Store store.BNK02Store
	bankAccts  clients.BankAccountClient
	vault      clients.VaultClient
}

// RegisterBNK02Routes registers BNK-02's routes on r. Called separately from
// RegisterRoutes in cmd/server/main.go.
//
// Each route is registered by its full path, NOT under a mounted
// r.Route("/v1/banking/connections", ...) subrouter. RegisterRoutes already
// mounts "/v1/banking", and chi gives every request under the more specific
// mount to that mount: a second subrouter at "/v1/banking/connections"
// therefore captured POST /v1/banking/connections, GET /v1/banking/
// connections/{id} and GET .../{id}/account-number, had no handler for them,
// and answered 404 — in the assembled server only; tests that mounted
// RegisterRoutes alone never saw it. Only the /v1/banking/accounts aliases
// worked. Full-path routes sit beside the /v1/banking mount instead of
// shadowing it (TestAssembledRouter_ConnectionRoutesAreReachable).
func RegisterBNK02Routes(r chi.Router, h *Handler, bnk02Store store.BNK02Store, bankAccts clients.BankAccountClient, vault clients.VaultClient) {
	bh := &BNK02Handler{Handler: h, bnk02Store: bnk02Store, bankAccts: bankAccts, vault: vault}
	// Registered as full paths, not r.Route("/v1/banking/connections", ...):
	// a Route/Mount there shadowed RegisterRoutes' own /v1/banking subrouter,
	// so GET/POST /v1/banking/connections, GET /v1/banking/connections/{id}
	// and GET /v1/banking/connections/{id}/statements all answered 404.
	const p = "/v1/banking/connections"
	r.Post(p+"/request", bh.InitiateConnection)
	r.Get(p+"/{id}/events", bh.GetConnectionEvents)
	r.Post(p+"/{id}/complete-authorization", bh.CompleteConnectionAuthorization)
	r.Post(p+"/{id}/activate", bh.ActivateConnection)
	r.Post(p+"/{id}/refresh", bh.RefreshConnection)
	r.Post(p+"/{id}/trigger-reconsent", bh.TriggerReconsent)
	// SPEC_DEVIATIONS.md documents ReconsentConnection as /reconsent.
	r.Post(p+"/{id}/reconsent", bh.TriggerReconsent)
	r.Post(p+"/{id}/suspend", bh.SuspendConnection)
	r.Post(p+"/{id}/revoke", bh.RevokeConnection)
	r.Post(p+"/{id}/reconnect", bh.ReconnectProvider)
	r.Post(p+"/{id}/rotate-credential", bh.RotateConnectionCredential)
	r.Post("/v1/banking/region-policies", bh.CreateRegionPolicy)
}

func (h *BNK02Handler) fetchConnectionForAuth(w http.ResponseWriter, r *http.Request, id string) (*domain.BankConnection, bool) {
	conn, err := h.store.GetConnectionByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, domain.ErrConnectionNotFound) {
			writeErrorCode(w, http.StatusNotFound, "connection_not_found", "bank connection not found")
			return nil, false
		}
		h.logger.Error("fetchConnectionForAuth: store unavailable", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to load bank connection")
		return nil, false
	}
	return conn, true
}

// writeConnectionStateConflict refuses a command the connection's current
// status does not permit. A REVOKED connection is the Banking §4
// CONNECTION_REVOKED condition (B18): revoked consent can neither be used nor
// reactivated, and a caller must be able to tell that from a connection that
// is merely in the wrong step of its lifecycle.
func writeConnectionStateConflict(w http.ResponseWriter, status, detail string) {
	if status == domain.ConnStatusRevoked {
		writeErrorCode(w, http.StatusConflict, "connection_revoked", domain.ErrConnectionRevoked.Error())
		return
	}
	writeErrorCode(w, http.StatusConflict, "invalid_transition", detail)
}

func (h *BNK02Handler) writeConnectionErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrConnectionRevoked):
		writeErrorCode(w, http.StatusConflict, "connection_revoked", domain.ErrConnectionRevoked.Error())
	case errors.Is(err, domain.ErrConnectionNotFound):
		writeErrorCode(w, http.StatusNotFound, "connection_not_found", "bank connection not found")
	case errors.Is(err, domain.ErrInvalidConnectionTransition):
		writeErrorCode(w, http.StatusConflict, "invalid_transition", "bank connection is not in a state that permits this action")
	default:
		h.logger.Error("bank connection operation failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "bank connection operation failed")
	}
}

// requireNewCredentialExpiry rejects a missing or already-expired expiry on
// every command that installs a token: "short-lived credentials preferred"
// is only true if a caller cannot record a dead one as healthy.
func (h *BNK02Handler) requireNewCredentialExpiry(w http.ResponseWriter, expiresAt time.Time) bool {
	if expiresAt.IsZero() || !expiresAt.After(time.Now()) {
		writeError(w, http.StatusBadRequest, "token_expires_at must be a future timestamp")
		return false
	}
	return true
}

// requireUsableCredential guards the commands that return a connection to
// ACTIVE on an existing token. An expired or absent lease is an explicit
// degradation, never a silent activation.
func (h *BNK02Handler) requireUsableCredential(w http.ResponseWriter, conn *domain.BankConnection) bool {
	if conn.TokenLeaseRef == "" || conn.TokenExpiresAt == nil || !conn.TokenExpiresAt.After(time.Now()) {
		writeErrorCode(w, http.StatusConflict, "connection_authorization_expired", "bank connection authorization is expired; complete authorization again")
		return false
	}
	return true
}

// enforceRegionPolicy is BNK-02's region/residency check: it must run
// before REQUESTED->AUTHORIZING (CompleteConnectionAuthorization) and
// before AUTHORIZING->ACTIVE (ActivateConnection). A legal entity with no
// configured bank_region_policies rows has no restriction — see
// IsRegionAllowed's own doc comment — so this is a no-op for every legal
// entity that hasn't opted in. Writes the HTTP response itself and
// returns false on refusal, matching fetchConnectionForAuth's convention.
func (h *BNK02Handler) enforceRegionPolicy(w http.ResponseWriter, r *http.Request, tenantID string, conn *domain.BankConnection) bool {
	allowed, err := h.bnk02Store.IsRegionAllowed(r.Context(), tenantID, conn.LegalEntityID, conn.Region)
	if err != nil {
		h.logger.Error("enforceRegionPolicy: store unavailable", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to evaluate region policy")
		return false
	}
	if !allowed {
		writeErrorCode(w, http.StatusForbidden, "region_not_allowed", domain.ErrConnectionRegionNotAllowed.Error())
		return false
	}
	// Make the fail-open path visible in telemetry: an allowed result
	// because the legal entity has zero configured policy rows is a
	// meaningfully different, weaker guarantee than "explicitly allowed by
	// policy" — this is the deliberate opt-in-per-entity decision, not a
	// bug, but it should be discoverable, not silent.
	if hasPolicy, err := h.bnk02Store.HasRegionPolicy(r.Context(), tenantID, conn.LegalEntityID); err == nil && !hasPolicy {
		h.logger.Warn("enforceRegionPolicy: legal entity has no configured region policy — connection allowed unrestricted",
			zap.String("legal_entity_id", conn.LegalEntityID), zap.String("region", conn.Region))
	}
	return true
}

type createRegionPolicyRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	Region        string `json:"region"`
}

// CreateRegionPolicy handles POST /v1/banking/region-policies — the
// operational entry point that opts a legal entity into region/residency
// enforcement by naming its first allowed region. Authorized per legal
// entity, the same boundary as InitiateConnection: deciding which regions
// a legal entity's connections may use is a business decision scoped to
// that entity, not a platform-level control activity.
func (h *BNK02Handler) CreateRegionPolicy(w http.ResponseWriter, r *http.Request) {
	var req createRegionPolicyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.LegalEntityID == "" || req.Region == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id and region are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	rp, err := h.bnk02Store.CreateRegionPolicy(r.Context(), domain.CreateRegionPolicyParams{
		TenantID: tenantID, LegalEntityID: req.LegalEntityID, Region: req.Region, ActorPrincipalID: principalID,
	})
	if err != nil {
		if errors.Is(err, domain.ErrRegionPolicyAlreadyExists) {
			writeErrorCode(w, http.StatusConflict, "region_policy_exists", err.Error())
			return
		}
		h.logger.Error("CreateRegionPolicy: store unavailable", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to create region policy")
		return
	}
	writeJSON(w, http.StatusCreated, rp)
}

type initiateConnectionRequest struct {
	LegalEntityID  string   `json:"legal_entity_id"`
	BankAccountID  string   `json:"bank_account_id"`
	ProviderRef    string   `json:"provider_ref"`
	BankName       string   `json:"bank_name"`
	Region         string   `json:"region"`
	RequestedScope []string `json:"requested_scope"`
	CorrelationID  string   `json:"correlation_id"`
}

// InitiateConnection handles POST /v1/banking/connections/request —
// BNK-02's real entry point. Validates bank_account_id against
// treasury-svc's real BNK-01 before ever creating a REQUESTED row, so a
// connection can never point at an account that doesn't exist or belongs
// to another tenant.
func (h *BNK02Handler) InitiateConnection(w http.ResponseWriter, r *http.Request) {
	var req initiateConnectionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.LegalEntityID == "" || req.BankAccountID == "" || req.BankName == "" || req.CorrelationID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id, bank_account_id, bank_name and correlation_id are required")
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, BANKING_CONNECTION_CREATE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	account, err := h.bankAccts.VerifyBankAccount(r.Context(), tenantID, req.BankAccountID, principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.logger.Error("InitiateConnection: bank account verification failed", zap.Error(err))
		writeErrorCode(w, http.StatusFailedDependency, "bank_account_unverified", "referenced bank_account_id could not be verified against treasury-svc")
		return
	}
	// A connection may only bind an account owned by the legal entity the
	// caller named. Without this, an operator authorized for entity A could
	// attach entity B's account and consume it under A's consent.
	if account.LegalEntityID == "" || account.LegalEntityID != req.LegalEntityID {
		writeErrorCode(w, http.StatusUnprocessableEntity, "bank_account_entity_mismatch", "referenced bank_account_id does not belong to the requested legal entity")
		return
	}
	currency := strings.ToUpper(strings.TrimSpace(account.CurrencyCode))
	if currency == "" {
		h.logger.Error("InitiateConnection: verified bank account has no currency", zap.String("bank_account_id", req.BankAccountID))
		writeErrorCode(w, http.StatusFailedDependency, "bank_account_currency_missing", "verified bank account has no currency")
		return
	}

	conn, created, err := h.bnk02Store.InitiateConnection(r.Context(), domain.InitiateConnectionParams{
		TenantID: tenantID, LegalEntityID: req.LegalEntityID, BankAccountID: req.BankAccountID,
		ProviderRef: req.ProviderRef, BankName: req.BankName, Region: req.Region, Currency: currency,
		RequestedScope: req.RequestedScope, CreatedByPrincipalID: principalID, CorrelationID: req.CorrelationID,
		RequestCorrelationID: r.Header.Get("X-Correlation-ID"),
	})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, conn)
}

func (h *BNK02Handler) GetConnectionEvents(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	events, err := h.bnk02Store.ListConnectionEvents(r.Context(), tenantID, id)
	if err != nil {
		h.logger.Error("GetConnectionEvents: store unavailable", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to list connection events")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"events": events, "total": len(events)})
}

type completeAuthorizationRequest struct {
	TokenLeaseRef  string    `json:"token_lease_ref"`
	TokenExpiresAt time.Time `json:"token_expires_at"`
	GrantedScope   []string  `json:"granted_scope"`
}

func (h *BNK02Handler) CompleteConnectionAuthorization(w http.ResponseWriter, r *http.Request) {
	var req completeAuthorizationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.TokenLeaseRef == "" {
		writeError(w, http.StatusBadRequest, "token_lease_ref is required")
		return
	}
	if !h.requireNewCredentialExpiry(w, req.TokenExpiresAt) {
		return
	}
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	if !domain.CanCompleteAuthorization(conn.Status) {
		writeConnectionStateConflict(w, conn.Status, "bank connection is not in a state that permits completing authorization")
		return
	}
	// Authorizing a scope outside the connection's recorded consent set
	// silently expands consent. InitiateConnection seeds consent_scope from
	// the requested scopes; after an authorization the column holds the
	// granted set. The service does not persist requested_scope separately,
	// so this is deliberately conservative on a second reconsent cycle (see
	// SPEC_DEVIATIONS.md B3).
	if !domain.ScopeSubset(req.GrantedScope, conn.ConsentScope) {
		writeErrorCode(w, http.StatusUnprocessableEntity, "scope_not_requested", "granted_scope contains a scope that was not requested")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	if !h.enforceRegionPolicy(w, r, tenantID, conn) {
		return
	}
	updated, err := h.bnk02Store.CompleteConnectionAuthorization(r.Context(), domain.CompleteConnectionAuthorizationParams{
		ConnectionID: id, TenantID: tenantID, TokenLeaseRef: req.TokenLeaseRef, TokenExpiresAt: req.TokenExpiresAt,
		GrantedScope: req.GrantedScope, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *BNK02Handler) ActivateConnection(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	if !domain.CanActivate(conn.Status) {
		writeConnectionStateConflict(w, conn.Status, "bank connection is not AUTHORIZING and cannot be activated")
		return
	}
	if !h.requireUsableCredential(w, conn) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	if !h.enforceRegionPolicy(w, r, tenantID, conn) {
		return
	}
	updated, err := h.bnk02Store.ActivateConnection(r.Context(), domain.ActivateConnectionParams{ConnectionID: id, TenantID: tenantID, ActorPrincipalID: principalID})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

type refreshConnectionRequest struct {
	NewTokenLeaseRef  string    `json:"new_token_lease_ref"`
	NewTokenExpiresAt time.Time `json:"new_token_expires_at"`
}

func (h *BNK02Handler) RefreshConnection(w http.ResponseWriter, r *http.Request) {
	var req refreshConnectionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.NewTokenLeaseRef == "" {
		writeError(w, http.StatusBadRequest, "new_token_lease_ref is required")
		return
	}
	if !h.requireNewCredentialExpiry(w, req.NewTokenExpiresAt) {
		return
	}
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	if !domain.CanRefresh(conn.Status) {
		writeConnectionStateConflict(w, conn.Status, "bank connection is not in a state that permits a refresh")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	updated, err := h.bnk02Store.RefreshConnection(r.Context(), domain.RefreshConnectionParams{
		ConnectionID: id, TenantID: tenantID, NewTokenLeaseRef: req.NewTokenLeaseRef, NewTokenExpiresAt: req.NewTokenExpiresAt, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

type reasonBody struct {
	Reason string `json:"reason"`
}

func (h *BNK02Handler) TriggerReconsent(w http.ResponseWriter, r *http.Request) {
	var req reasonBody
	_ = json.NewDecoder(r.Body).Decode(&req)
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	if !domain.CanTriggerReconsent(conn.Status) {
		writeConnectionStateConflict(w, conn.Status, "bank connection is not in a state that permits triggering reconsent")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	updated, err := h.bnk02Store.TriggerReconsent(r.Context(), domain.TriggerReconsentParams{ConnectionID: id, TenantID: tenantID, Reason: req.Reason, ActorPrincipalID: principalID})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *BNK02Handler) SuspendConnection(w http.ResponseWriter, r *http.Request) {
	var req reasonBody
	_ = json.NewDecoder(r.Body).Decode(&req)
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	if !domain.CanSuspendConnection(conn.Status) {
		writeConnectionStateConflict(w, conn.Status, "bank connection is not ACTIVE/DEGRADED and cannot be suspended")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	// Suspension is reversible: the spec's lifecycle allows SUSPENDED to
	// recover through ReconnectProvider. Revoking the vault lease here left
	// the recovered ACTIVE connection pointing at a dead credential. Only
	// RevokeConnection (and rotation of the old lease) destroys credentials.
	updated, err := h.bnk02Store.SuspendConnection(r.Context(), domain.SuspendConnectionParams{ConnectionID: id, TenantID: tenantID, Reason: req.Reason, ActorPrincipalID: principalID})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// RevokeConnection is the real fix for the spec's own named negative path
// "revoked bank consent still used": the vault lease is revoked for real
// first, then the connection is marked REVOKED — a terminal state a DB
// trigger (migration 003) refuses to ever mutate again.
func (h *BNK02Handler) RevokeConnection(w http.ResponseWriter, r *http.Request) {
	var req reasonBody
	_ = json.NewDecoder(r.Body).Decode(&req)
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	if !domain.CanRevokeConnection(conn.Status) {
		writeErrorCode(w, http.StatusConflict, "connection_revoked", "bank connection is already REVOKED")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_REVOKE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	if err := h.vault.RevokeLease(r.Context(), tenantID, conn.TokenLeaseRef, principalID, r.Header.Get("X-Correlation-ID")); err != nil {
		h.logger.Error("RevokeConnection: vault revoke failed", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "vault_unavailable", "secret vault unavailable")
		return
	}
	updated, err := h.bnk02Store.RevokeConnection(r.Context(), domain.RevokeConnectionParams{ConnectionID: id, TenantID: tenantID, Reason: req.Reason, ActorPrincipalID: principalID})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *BNK02Handler) ReconnectProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	if !domain.CanReconnectProvider(conn.Status) {
		writeConnectionStateConflict(w, conn.Status, "bank connection is not in a state that permits reconnecting")
		return
	}
	// DEGRADED/SUSPENDED recover on the existing provider session, so the
	// lease must still be usable. RECONSENT_REQUIRED deliberately re-enters
	// AUTHORIZING instead and gets a fresh credential there.
	if conn.Status != domain.ConnStatusReconsentRequired && !h.requireUsableCredential(w, conn) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	updated, err := h.bnk02Store.ReconnectProvider(r.Context(), domain.ReconnectProviderParams{ConnectionID: id, TenantID: tenantID, ActorPrincipalID: principalID})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

type rotateCredentialRequest struct {
	NewTokenLeaseRef  string    `json:"new_token_lease_ref"`
	NewTokenExpiresAt time.Time `json:"new_token_expires_at"`
}

func (h *BNK02Handler) RotateConnectionCredential(w http.ResponseWriter, r *http.Request) {
	var req rotateCredentialRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.NewTokenLeaseRef == "" {
		writeError(w, http.StatusBadRequest, "new_token_lease_ref is required")
		return
	}
	if !h.requireNewCredentialExpiry(w, req.NewTokenExpiresAt) {
		return
	}
	id := chi.URLParam(r, "id")
	conn, ok := h.fetchConnectionForAuth(w, r, id)
	if !ok {
		return
	}
	if !domain.CanRotateCredential(conn.Status) {
		writeConnectionStateConflict(w, conn.Status, "bank connection is not in a state that permits credential rotation")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, BANKING_CONNECTION_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	// Revoke the old lease for real before switching to the new reference
	// — a rotation must not leave the old credential live.
	if err := h.vault.RevokeLease(r.Context(), tenantID, conn.TokenLeaseRef, principalID, r.Header.Get("X-Correlation-ID")); err != nil {
		h.logger.Error("RotateConnectionCredential: vault revoke of old lease failed", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "vault_unavailable", "secret vault unavailable")
		return
	}
	updated, err := h.bnk02Store.RotateConnectionCredential(r.Context(), domain.RotateConnectionCredentialParams{
		ConnectionID: id, TenantID: tenantID, NewTokenLeaseRef: req.NewTokenLeaseRef, NewTokenExpiresAt: req.NewTokenExpiresAt, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeConnectionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
