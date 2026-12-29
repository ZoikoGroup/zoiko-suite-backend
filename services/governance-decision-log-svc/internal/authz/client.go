// Package authz provides a client for confirming, via authorization-svc,
// that a principal is actually allowed to mutate this service's governance decision ledger.
//
// Doctrine (03-microservices.md §17.1): no service self-authorizes a
// material action. This service shipped without a gate of any kind, so
// anyone able to reach its port could write to it.
//
// This client FAILS CLOSED. An unreachable, slow, or misbehaving
// authorization-svc rejects the mutation; it never silently permits it.
package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5/middleware"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"

	svcenvelope "zoiko.io/governance-decision-log-svc/internal/envelope"
)

// Sentinel errors, mapped to HTTP status codes by the handler.
var (
	// ErrDenied is an explicit DENIED decision (403 Forbidden).
	ErrDenied = errors.New("authorization denied")
	// ErrUnavailable means no decision could be obtained (503). Callers must
	// fail closed — the mutation does not proceed.
	ErrUnavailable = errors.New("authorization service unavailable")
)

// Client is the narrow interface the handler depends on.
type Client interface {
	// CheckAllowed returns nil only on a GRANTED decision.
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
	// ProbeAllowed is CheckAllowed for one of several alternatives the caller
	// tries in turn (a decision's entity before the platform scope): it tells
	// authorization-svc so ("probe": true), and authorization-svc then keeps
	// a DENY in access_decision_log without relaying it to this ledger. The
	// last alternative must be asked with CheckAllowed, so a refusal still
	// reaches the ledger (walkthrough F1, 15 Dec 2026).
	ProbeAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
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

// HTTPClient implements Client against a real authorization-svc instance.
type HTTPClient struct {
	baseURL string
	http    *http.Client
	log     *zap.Logger

	cacheMu     sync.Mutex
	cache       map[string]cachedDecision
	cacheWrites int

	// workload is the name on this service's client certificate when the
	// client calls over mTLS. That hop's X-Workload-Id must name it: a
	// forwarded caller's workload (policy-svc, admitted here as a peer) over
	// this service's certificate is refused by authorization-svc as
	// workload_identity_mismatch.
	workload string
}

// NewHTTPClient constructs an HTTPClient bound to baseURL, e.g.
// "http://authorization-svc:8089".
func NewHTTPClient(baseURL string, log *zap.Logger) *HTTPClient {
	return &HTTPClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		log:     log,
		// Tight timeout — a mutation must not stall indefinitely because
		// authorization-svc is slow.
		http:  &http.Client{Timeout: authzTimeout()},
		cache: make(map[string]cachedDecision),
	}
}

// NewClientWithHTTPClient is NewHTTPClient but with a caller-supplied
// *http.Client — used for the mTLS pilot, where the client's Transport
// already carries this service's leaf certificate and trusts
// authorization-svc's CA (see internal/mtls.Identity.HTTPClient).
func NewClientWithHTTPClient(baseURL string, log *zap.Logger, httpClient *http.Client) *HTTPClient {
	return &HTTPClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		log:     log,
		http:    httpClient,
		cache:   make(map[string]cachedDecision),
	}
}

// WithWorkload names the workload on the client certificate (mTLS only).
func (c *HTTPClient) WithWorkload(name string) *HTTPClient {
	c.workload = name
	return c
}

type authorizeRequest struct {
	PrincipalID   string `json:"principal_id"`
	LegalEntityID string `json:"legal_entity_id"`
	ActionType    string `json:"action_type"`
	Probe         bool   `json:"probe,omitempty"`
}

// authorizeResponse matches authorization-svc. Both GRANTED and DENIED come
// back as HTTP 200 — the status reflects "the evaluation succeeded", not the
// outcome — so the body must always be read.
type authorizeResponse struct {
	DecisionOutcome  string `json:"decision_outcome"`
	DecisionBasis    string `json:"decision_basis"`
	AccessDecisionID string `json:"access_decision_id"`
}

func (c *HTTPClient) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	return c.check(ctx, principalID, legalEntityID, actionType, false)
}

// ProbeAllowed — see Client.
func (c *HTTPClient) ProbeAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	return c.check(ctx, principalID, legalEntityID, actionType, true)
}

func (c *HTTPClient) check(ctx context.Context, principalID, legalEntityID, actionType string, probe bool) error {
	// The tenant is part of the question: checkAllowedLive forwards the
	// envelope's X-Tenant-Id and authorization-svc matches a role's tenant to
	// it. Keyed without it, a decision for one tenant answered another for
	// the cache TTL — a DENY for a relay's record in tenant B refused tenant
	// A's records (3 Dec 2026), and a GRANT could admit the reverse.
	key := tenantOf(ctx) + "|" + principalID + "|" + legalEntityID + "|" + actionType
	// A probe is cached apart from a plain check: a cached probe answering a
	// plain check would mean authorization-svc was never asked the plain
	// question, and its DENY would never reach the ledger.
	if probe {
		key += "|probe"
	}

	if decision, hit := c.lookupCache(key); hit {
		return decision
	}

	err := c.checkAllowedLive(ctx, principalID, legalEntityID, actionType, probe)

	// Cache the decision itself (GRANTED or DENIED), never an unavailable
	// outcome — see the doc comment on decisionCacheTTL.
	if err == nil || errors.Is(err, ErrDenied) {
		c.storeCache(key, err)
	}

	return err
}

// tenantOf is the X-Tenant-Id checkAllowedLive sends: the caller's envelope
// tenant, or none.
func tenantOf(ctx context.Context) string {
	if env, ok := svcenvelope.FromContext(ctx); ok {
		return env.TenantID
	}
	return ""
}

// lookupCache returns the cached decision for key and whether it is still
// within decisionCacheTTL. An expired entry is evicted on read.
func (c *HTTPClient) lookupCache(key string) (error, bool) {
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
// (principal, entity, action) combinations doesn't grow the map
// unboundedly between reads of the same key.
func (c *HTTPClient) storeCache(key string, decision error) {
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

// checkAllowedLive is the real, uncached call to authorization-svc.
func (c *HTTPClient) checkAllowedLive(ctx context.Context, principalID, legalEntityID, actionType string, probe bool) error {
	body, err := json.Marshal(authorizeRequest{
		PrincipalID:   principalID,
		LegalEntityID: legalEntityID,
		ActionType:    actionType,
		Probe:         probe,
	})
	if err != nil {
		return fmt.Errorf("marshal authorize request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/authorize", bytes.NewReader(body))
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")

	// authorization-svc validates the same canonical envelope contract this
	// service does and answers 400 envelope_incomplete without it. A non-200 is
	// treated as unavailable below, so an unforwarded envelope turned EVERY
	// gated write into a 503 that reads like an outage rather than a missing
	// header. Same defect, same fix as 3c618c2 (HR) and dbf6e45 (notification).
	//
	// The values are the CALLER's, taken from the envelope the middleware
	// already parsed into this request's context. Minting fresh ones would
	// satisfy the contract and lose the only thing it is for: a decision in
	// access_decision_log traceable to the request that caused it.
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)

	authzRequestID := middleware.GetReqID(ctx)
	// Service-to-service. "system" is in the contract's accepted set; the
	// caller's own channel replaces it when the envelope carries one.
	authzSourceChannel := "system"
	if env, ok := svcenvelope.FromContext(ctx); ok {
		if env.TenantID != "" {
			req.Header.Set("X-Tenant-Id", env.TenantID)
		}
		if env.RequestID != "" {
			authzRequestID = env.RequestID
		}
		if env.SourceChannel != "" {
			authzSourceChannel = string(env.SourceChannel)
		}
		if env.CorrelationID != "" {
			req.Header.Set("X-Correlation-ID", env.CorrelationID)
		}
		if env.CausationID != "" {
			req.Header.Set("X-Causation-Id", env.CausationID)
		}
	}
	req.Header.Set("X-Request-Id", authzRequestID)
	req.Header.Set("X-Source-Channel", authzSourceChannel)
	// One decision per (request, action): an inbound request may authorize
	// several actions, and each is its own decision to record.
	req.Header.Set("Idempotency-Key", authzRequestID+":"+actionType)
	// Forward the caller's canonical envelope. Without this the outbound request
	// carried Content-Type and nothing else, authorization-svc refused it with 401
	// envelope_incomplete, and this client turned that into "authorization service
	// unavailable" -- failing closed on every authorized write while
	// authorization-svc was healthy and answering correctly.
	svcenvelope.ForwardTo(ctx, req)
	// And the verified identity envelope, for authorization-svc's identity
	// assertion check (AUTHZ_IDENTITY_ASSERTION).
	idenv.Forward(ctx, req)
	if c.workload != "" {
		req.Header.Set("X-Workload-Id", c.workload)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("authorization-svc unreachable — failing closed",
			zap.String("principal_id", principalID),
			zap.String("action_type", actionType),
			zap.Error(err),
		)
		return ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		c.log.Error("unexpected response from authorization-svc — failing closed",
			zap.Int("status", resp.StatusCode),
			zap.String("action_type", actionType),
			zap.ByteString("body", respBody),
		)
		return ErrUnavailable
	}

	var out authorizeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		c.log.Error("unreadable decision body from authorization-svc — failing closed",
			zap.String("action_type", actionType), zap.Error(err))
		return ErrUnavailable
	}
	if out.DecisionOutcome != "GRANTED" {
		c.log.Info("authorization denied",
			zap.String("principal_id", principalID),
			zap.String("action_type", actionType),
			zap.String("decision_basis", out.DecisionBasis),
			zap.String("access_decision_id", out.AccessDecisionID),
		)
		return ErrDenied
	}
	return nil
}

// PermitAllClient is the local-development stub. NewClient refuses to build
// it outside local development, so no production deployment can silently
// fall back to it.
type PermitAllClient struct{ log *zap.Logger }

func NewPermitAllClient(log *zap.Logger) *PermitAllClient { return &PermitAllClient{log: log} }

// ProbeAllowed permits too (local development only).
func (c *PermitAllClient) ProbeAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	return c.CheckAllowed(ctx, principalID, legalEntityID, actionType)
}

func (c *PermitAllClient) CheckAllowed(_ context.Context, principalID, _, actionType string) error {
	c.log.Debug("authz stub — permitted (local development only)",
		zap.String("principal_id", principalID),
		zap.String("action_type", actionType),
	)
	return nil
}

// devPlaceholderURLs are AUTHZ_SERVICE_URL values that mean "not wired yet".
var devPlaceholderURLs = map[string]bool{
	"":                         true,
	"http://authorization-svc": true,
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

// NewClient picks the client for the environment, refusing to start
// production or staging without a real Authorization Service.
func NewClient(env, baseURL string, log *zap.Logger) (Client, error) {
	isProdOrStaging := strings.EqualFold(env, "production") || strings.EqualFold(env, "staging")
	trimmed := strings.TrimRight(baseURL, "/")
	isPlaceholder := devPlaceholderURLs[trimmed]

	if isProdOrStaging {
		if isPlaceholder {
			return nil, fmt.Errorf("security violation: AUTHZ_SERVICE_URL (%q) is a placeholder in %s environment", baseURL, env)
		}
		if reason := nonProductionURL(trimmed); reason != "" {
			return nil, fmt.Errorf("security violation: AUTHZ_SERVICE_URL (%q) is %s and cannot address authorization-svc in %s environment", baseURL, reason, env)
		}
	}
	if !isPlaceholder {
		log.Info("using HTTP authorization client", zap.String("url", baseURL))
		return NewHTTPClient(baseURL, log), nil
	}
	log.Warn("using PERMIT-ALL authorization stub — wire real AuthZ before production")
	return NewPermitAllClient(log), nil
}

// authzTimeout is the bound on one call to authorization-svc.
//
// TWO SECONDS WAS RIGHT AND IS NOT ANY MORE. It was chosen when every service
// and the database sat on one Docker network, where an authorize call is a
// sub-millisecond hop. authorization-svc now writes an access_decision_log row
// to a managed Postgres before it answers -- doctrine requires the artifact
// before the caller gets a decision -- so the call costs a real round trip to
// wherever that database lives. Measured at ~1.6s against a Supabase pooler on
// another continent, which fits inside 2s until it does not: the failure is
// "context canceled" at exactly 2.000s, surfaced as authz_unavailable, and the
// write is refused for a reason that has nothing to do with authorization.
//
// Kept as an environment knob with the original default, so nothing changes for
// a co-located deployment and a high-latency one can say so.
func authzTimeout() time.Duration {
	if raw := os.Getenv("AUTHZ_HTTP_TIMEOUT_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 2 * time.Second
}
