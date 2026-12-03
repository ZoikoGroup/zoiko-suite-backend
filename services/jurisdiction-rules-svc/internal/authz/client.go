// Package authz provides the Authorization Service client interface and implementations.
//
// Per doctrine: no domain service self-authorizes a material action.
// Every mutating API call in jurisdiction-rules-svc must receive an
// authorization decision from the Authorization Service before proceeding.
//
// The HTTP client FAILS CLOSED. An unreachable, slow, or misbehaving
// authorization-svc rejects the mutation; it never silently permits it.
// Until 2026-08-05 HTTPAuthZClient.Authorize was a TODO that returned nil
// unconditionally — so any deployment with a non-placeholder
// AUTHZ_SERVICE_URL (which is exactly what the production-startup guard
// below forces) permitted every admin mutation without a decision. Same
// posture as bank-reconciliation-svc and evidence-requirements-svc.
package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"

	svcenvelope "zoiko.io/jurisdiction-rules-svc/internal/envelope"
)

// AuthorizationClient is the contract for authorizing mutations.
//
// principalID is the acting principal resolved from the gateway-verified
// identity envelope. scopeID is the authorization scope the decision is
// evaluated in — jurisdiction data is platform-wide reference data with no
// tenant or legal entity of its own, so callers pass the configured
// platform scope (see Config.AuthZPlatformScopeID); authorization-svc
// rejects an empty legal_entity_id outright.
//
// envelope carries the canonical request context (tenant, correlation, request
// id, source channel, idempotency key) for attribution in authorization-svc's
// decision log. May be nil for internal/legacy calls.
type AuthorizationClient interface {
	// Authorize returns nil if the action is permitted.
	// Returns ErrUnauthorized if denied; ErrAuthZUnavailable if the service
	// is unreachable or answers in a way that cannot be read as a decision.
	Authorize(ctx context.Context, principalID, scopeID, resource, action string, envelope *svcenvelope.Envelope) error
}

// Sentinel errors — mapped to HTTP status codes in handlers.
var (
	// ErrUnauthorized is returned when the Authorization Service denies the action (403 Forbidden).
	ErrUnauthorized = fmt.Errorf("authorization denied")
	// ErrAuthZUnavailable is returned when the Authorization Service cannot be reached (503 Service Unavailable).
	// Callers must fail-closed — no mutation proceeds without an authz decision.
	ErrAuthZUnavailable = fmt.Errorf("authorization service unavailable")
)

// StubAuthZClient is the development/CI stub.
// Every mutation permits by default during local development and testing only.
// NewClient refuses to construct it in production or staging.
type StubAuthZClient struct {
	log *zap.Logger
}

func NewStubAuthZClient(log *zap.Logger) *StubAuthZClient {
	return &StubAuthZClient{log: log}
}

func (c *StubAuthZClient) Authorize(_ context.Context, principalID, _, resource, action string, _ *svcenvelope.Envelope) error {
	c.log.Debug("authz stub — permitted (wire real AuthZ before production)",
		zap.String("principal_id", principalID),
		zap.String("resource", resource),
		zap.String("action", action),
	)
	return nil
}

// decisionCacheTTL bounds how long a GRANTED/DENIED decision from
// authorization-svc may be reused locally before it is asked again.
//
// Doc 05 (Security Architecture Specification) §6.5 anticipates exactly
// this cost: "For Tier 0 and latency-sensitive services, policy and
// authorization evaluation may use high-speed distributed enforcement
// patterns, including local policy caches... provided policy source
// remains centralized, policy provenance is auditable, stale decision
// risk is bounded, fail-safe behavior is defined." This constant is that
// bound — short enough that a permission revocation or role change
// propagates within one cache generation, long enough to absorb the
// repeat checks a single user action or request burst produces.
//
// Only real GRANTED/DENIED decisions are ever cached. An unreachable or
// misbehaving authorization-svc is never cached — that would turn one
// transient outage into a standing permit-or-deny for every subsequent
// caller on this instance, which defeats fail-closed.
const decisionCacheTTL = 5 * time.Second

type cachedDecision struct {
	deniedErr error
	expiresAt time.Time
}

// HTTPAuthZClient is the production implementation against authorization-svc.
type HTTPAuthZClient struct {
	baseURL string
	client  *http.Client
	log     *zap.Logger

	cacheMu     sync.Mutex
	cache       map[string]cachedDecision
	cacheWrites int
}

func NewHTTPAuthZClient(baseURL string, log *zap.Logger) *HTTPAuthZClient {
	return &HTTPAuthZClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		log:     log,
		client: &http.Client{
			Timeout: 2 * time.Second, // strict timeout — authz must not block the hot path
		},
		cache: make(map[string]cachedDecision),
	}
}

// NewHTTPAuthZClientWithHTTPClient is NewHTTPAuthZClient but with a
// caller-supplied *http.Client — used for the mTLS pilot, where the
// client's Transport already carries this service's leaf certificate and
// trusts authorization-svc's CA (see internal/mtls.NewClientHTTPClient).
func NewHTTPAuthZClientWithHTTPClient(baseURL string, httpClient *http.Client, log *zap.Logger) *HTTPAuthZClient {
	return &HTTPAuthZClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		log:     log,
		client:  httpClient,
		cache:   make(map[string]cachedDecision),
	}
}

// authorizeRequest matches authorization-svc's POST /v1/authorize body
// (services/authorization-svc/internal/handler/handler.go). All three
// fields are required — an empty one is answered with 400, which this
// client treats as unavailable (fail-closed), not as a denial.
type authorizeRequest struct {
	PrincipalID    string `json:"principal_id"`
	LegalEntityID  string `json:"legal_entity_id"`
	ActionType     string `json:"action_type"`
	TenantID       string `json:"tenant_id,omitempty"`
	RequestID      string `json:"request_id,omitempty"`
	CorrelationID  string `json:"correlation_id,omitempty"`
	SourceChannel  string `json:"source_channel,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`

	// The target (ZS-IAM-001 §8.1), recorded by authorization-svc in the
	// decision evidence. Without it a decision names an action but not the
	// jurisdiction or rule it was taken on.
	ResourceType string `json:"resource_type,omitempty"`
	ResourceID   string `json:"resource_id,omitempty"`
}

type resourceIDKey struct{}

// WithResourceID attaches the id of the record an authorization decision is
// about. Carried on the context so the AuthorizationClient interface — and
// every caller of it — stays unchanged.
func WithResourceID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, resourceIDKey{}, id)
}

// ResourceIDFrom returns the id WithResourceID attached, or "".
func ResourceIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(resourceIDKey{}).(string)
	return id
}

// authorizeResponse matches authorization-svc's response. Both GRANTED and
// DENIED come back as HTTP 200 — the status reflects "the evaluation
// succeeded", not the outcome, so the body must always be read.
type authorizeResponse struct {
	DecisionOutcome  string `json:"decision_outcome"`
	DecisionBasis    string `json:"decision_basis"`
	AccessDecisionID string `json:"access_decision_id"`
}

// ActionType renders a resource/action pair as the flat action_type vocabulary
// authorization-svc stores in permission bundles, e.g.
// ("jurisdiction_rule", "transition") → "JURISDICTION_RULE_TRANSITION".
func ActionType(resource, action string) string {
	return strings.ToUpper(resource + "_" + action)
}

func (c *HTTPAuthZClient) Authorize(ctx context.Context, principalID, scopeID, resource, action string, env *svcenvelope.Envelope) error {
	// The tenant is part of the question: the live call sends it as
	// X-Tenant-Id and authorization-svc matches a role's tenant to it, so a
	// decision cached without it answered another tenant's request for the
	// cache TTL (found in governance-decision-log-svc, 3 Dec 2026).
	tenantID := ""
	if env != nil {
		tenantID = env.TenantID
	} else if ctxEnv, ok := svcenvelope.FromContext(ctx); ok {
		tenantID = ctxEnv.TenantID
	}
	key := tenantID + "|" + principalID + "|" + scopeID + "|" + resource + "|" + action + "|" + ResourceIDFrom(ctx)

	if decision, hit := c.lookupCache(key); hit {
		return decision
	}

	err := c.authorizeLive(ctx, principalID, scopeID, resource, action, env)

	if err == nil || errors.Is(err, ErrUnauthorized) {
		c.storeCache(key, err)
	}

	return err
}

// lookupCache returns the cached decision for key and whether it is still
// within decisionCacheTTL. An expired entry is evicted on read.
func (c *HTTPAuthZClient) lookupCache(key string) (error, bool) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	d, ok := c.cache[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(d.expiresAt) {
		delete(c.cache, key)
		return nil, false
	}
	return d.deniedErr, true
}

// storeCache records a real GRANTED/DENIED decision. Every 1000th write
// sweeps expired entries so a long-lived instance with many distinct
// combinations doesn't grow the map unboundedly between reads of the same
// key.
func (c *HTTPAuthZClient) storeCache(key string, decision error) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	c.cache[key] = cachedDecision{deniedErr: decision, expiresAt: time.Now().Add(decisionCacheTTL)}

	c.cacheWrites++
	if c.cacheWrites%1000 == 0 {
		now := time.Now()
		for k, v := range c.cache {
			if now.After(v.expiresAt) {
				delete(c.cache, k)
			}
		}
	}
}

// authorizeLive is the real, uncached call to authorization-svc.
func (c *HTTPAuthZClient) authorizeLive(ctx context.Context, principalID, scopeID, resource, action string, env *svcenvelope.Envelope) error {
	actionType := ActionType(resource, action)

	reqBody := authorizeRequest{
		PrincipalID:   principalID,
		LegalEntityID: scopeID,
		ActionType:    actionType,
		ResourceType:  resource,
		ResourceID:    ResourceIDFrom(ctx),
	}

	if env != nil {
		reqBody.TenantID = env.TenantID
		reqBody.RequestID = env.RequestID
		reqBody.CorrelationID = env.CorrelationID
		reqBody.SourceChannel = string(env.SourceChannel)
		reqBody.IdempotencyKey = env.IdempotencyKey
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("marshal authorize request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/authorize", bytes.NewReader(body))
	if err != nil {
		return ErrAuthZUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	// authorization-svc validates the same canonical envelope contract this
	// service does and answers 401 envelope_incomplete without it — which
	// this client folded into the indistinguishable ErrAuthZUnavailable, so
	// a missing header on every single admin write read as authorization-svc
	// being down rather than a fixable gap in this client.
	//
	// The values are the CALLER's (audit X6 attribution): the envelope the
	// handler passed, else the one this service's middleware parsed into the
	// request's context — minting fresh ones would satisfy the contract and
	// lose a decision in access_decision_log traceable to its request.
	req.Header.Set(svcenvelope.HeaderActorSubjectID, principalID)
	req.Header.Set(svcenvelope.HeaderLegalEntityID, scopeID)

	if env == nil {
		if ctxEnv, ok := svcenvelope.FromContext(ctx); ok {
			env = &ctxEnv
		}
	}
	authzRequestID := middleware.GetReqID(ctx)
	authzSourceChannel := "system"
	if env != nil {
		if env.TenantID != "" {
			req.Header.Set(svcenvelope.HeaderTenantID, env.TenantID)
		}
		if env.CorrelationID != "" {
			req.Header.Set(svcenvelope.HeaderCorrelationID, env.CorrelationID)
		}
		if env.RequestID != "" {
			authzRequestID = env.RequestID
		}
		if env.SourceChannel != "" {
			authzSourceChannel = string(env.SourceChannel)
		}
	}
	req.Header.Set(svcenvelope.HeaderRequestID, authzRequestID)
	req.Header.Set("X-Source-Channel", authzSourceChannel)
	// One decision per (request, action): an inbound request may authorize
	// several actions, and each is its own decision to record.
	req.Header.Set("Idempotency-Key", authzRequestID+":"+actionType)

	// Forward the caller's canonical envelope for downstream traceability
	svcenvelope.ForwardTo(ctx, req)
	// And the verified identity envelope, for authorization-svc's identity
	// assertion check (AUTHZ_IDENTITY_ASSERTION).
	idenv.Forward(ctx, req)

	resp, err := c.client.Do(req)
	if err != nil {
		c.log.Error("authorization-svc unreachable — failing closed",
			zap.String("principal_id", principalID),
			zap.String("action_type", actionType),
			zap.Error(err),
		)
		return ErrAuthZUnavailable
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		c.log.Error("unexpected response from authorization-svc — failing closed",
			zap.Int("status", resp.StatusCode),
			zap.String("action_type", actionType),
			zap.ByteString("body", respBody),
		)
		return ErrAuthZUnavailable
	}

	var out authorizeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.log.Error("unreadable decision body from authorization-svc — failing closed",
			zap.String("action_type", actionType),
			zap.Error(err),
		)
		return ErrAuthZUnavailable
	}
	if out.DecisionOutcome != "GRANTED" {
		c.log.Info("authorization denied",
			zap.String("principal_id", principalID),
			zap.String("action_type", actionType),
			zap.String("decision_basis", out.DecisionBasis),
			zap.String("access_decision_id", out.AccessDecisionID),
		)
		return ErrUnauthorized
	}
	return nil
}

// devPlaceholderURLs are the AUTHZ_SERVICE_URL values that mean "nobody has
// wired this yet". "http://jurisdiction-svc:8082" is in the list because
// docker-compose.yml used to point this service's authz URL back at itself
// as a mock — harmless while Authorize was a no-op, a self-call 404 (and so
// a fail-closed 503 on every mutation) now that it is real.
var devPlaceholderURLs = map[string]bool{
	"":                             true,
	"http://authorization-svc":     true,
	"http://jurisdiction-svc:8082": true,
}

// reservedHostSuffixes are the domains RFC 2606 and RFC 6761 reserve for
// documentation and testing. Nothing deployed lives on one.
var reservedHostSuffixes = []string{
	".example.com", ".example.net", ".example.org",
	".example", ".invalid", ".test",
}

// nonProductionURL reports why baseURL cannot be a deployed authorization-svc,
// or "" if it might be one.
//
// It is a POSITIVE test for addresses that are provably local or reserved,
// never a guess at what a real hostname looks like. An unrecognised host is
// assumed real: a false positive here is a refusal to boot in production,
// which is a worse failure than the one this guard exists to prevent.
func nonProductionURL(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "not a parseable URL"
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "not an absolute URL with a host"
	}
	if ip := net.ParseIP(host); ip != nil {
		switch {
		case ip.IsLoopback():
			return "a loopback address"
		case ip.IsUnspecified():
			return "an unspecified address"
		}
		return ""
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return "a loopback address"
	}
	for _, suffix := range reservedHostSuffixes {
		if host == strings.TrimPrefix(suffix, ".") || strings.HasSuffix(host, suffix) {
			return "a reserved documentation or test domain"
		}
	}
	return ""
}

// NewClient constructs an AuthorizationClient based on environment and config.
// Production-startup guard: in production/staging a placeholder or empty
// baseURL is a fatal misconfiguration rather than a silent fallback to
// StubAuthZClient. "development" and "local" may use loopback addresses
// for a local authorization-svc.
//
// The permit-all stub is an explicit opt-in (allowStub, AUTHZ_ALLOW_STUB=true)
// and only in "local". ENV defaults to "local" and AUTHZ_SERVICE_URL to a
// placeholder, so choosing the stub from those two defaults alone meant a
// deployment that forgot ENV permitted every admin write with only a WARN.
func NewClient(env string, baseURL string, allowStub bool, log *zap.Logger) (AuthorizationClient, error) {
	isLocal := strings.EqualFold(env, "local")
	isDevOrLocal := isLocal || strings.EqualFold(env, "development")
	trimmed := strings.TrimRight(baseURL, "/")
	isPlaceholder := devPlaceholderURLs[trimmed]

	if !isDevOrLocal {
		if isPlaceholder {
			return nil, fmt.Errorf("security violation: cannot use StubAuthZClient or placeholder AuthZServiceURL (%q) in %s environment", baseURL, env)
		}
		if reason := nonProductionURL(trimmed); reason != "" {
			return nil, fmt.Errorf("security violation: AUTHZ_SERVICE_URL (%q) is %s and cannot address authorization-svc in %s environment", baseURL, reason, env)
		}
	}

	if !isPlaceholder {
		log.Info("using HTTP authorization client", zap.String("url", baseURL))
		return NewHTTPAuthZClient(baseURL, log), nil
	}

	// Only local development gets the stub, and only when asked for by name.
	if !isLocal || !allowStub {
		return nil, fmt.Errorf("AUTHZ_SERVICE_URL (%q) is a placeholder in %s environment: point it at authorization-svc, or set ENV=local and AUTHZ_ALLOW_STUB=true to run with the permit-all stub", baseURL, env)
	}
	log.Warn("using STUB authorization client — wire real AuthZ before production",
		zap.String("authz_service_url", baseURL),
	)
	return NewStubAuthZClient(log), nil
}
