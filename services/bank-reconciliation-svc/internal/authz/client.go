// Package authz provides a client for confirming, via authorization-svc,
// that a principal is actually allowed to perform a given bank
// reconciliation action.
//
// Doctrine (03-microservices.md): no service self-authorizes a material
// action. The Match/FlagException/CompleteStatement actions are checked
// against authorization-svc synchronously, fail-closed — an unreachable
// authorization-svc rejects the action, it never silently permits it. This
// is financial data, so this client is wired for real from day one (unlike
// some Phase 1 services that shipped with a documented stub-first posture).
package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// Client is the narrow interface the handler depends on.
type Client interface {
	// CheckAllowed returns nil if principalID is authorized to perform
	// actionType within legalEntityID. Returns domain.ErrAuthorizationDenied
	// if authorization-svc says DENIED, or
	// domain.ErrAuthorizationServiceUnavailable if it cannot be reached —
	// callers must fail-closed on the latter.
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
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
}

// NewHTTPClient constructs an HTTPClient bound to baseURL, e.g.
// "http://authorization-svc:8089" (no trailing slash).
func NewHTTPClient(baseURL string, log *zap.Logger) *HTTPClient {
	return &HTTPClient{
		baseURL: baseURL,
		log:     log,
		// Tight timeout — an invoice action must not stall indefinitely
		// because authorization-svc is slow.
		http:  &http.Client{Timeout: 2 * time.Second, Transport: newRetryTransport()},
		cache: make(map[string]cachedDecision),
	}
}

// NewHTTPClientWithHTTPClient is NewHTTPClient but with a caller-supplied
// *http.Client — used for the mTLS pilot, where the client's Transport
// already carries this service's leaf certificate and trusts
// authorization-svc's CA (see internal/mtls.NewClientHTTPClient).
func NewHTTPClientWithHTTPClient(baseURL string, httpClient *http.Client, log *zap.Logger) *HTTPClient {
	return &HTTPClient{
		baseURL: baseURL,
		log:     log,
		http:    httpClient,
		cache:   make(map[string]cachedDecision),
	}
}

type authorizeRequest struct {
	PrincipalID   string `json:"principal_id"`
	LegalEntityID string `json:"legal_entity_id"`
	ActionType    string `json:"action_type"`
}

type authorizeResponse struct {
	DecisionOutcome  string   `json:"decision_outcome"`
	DecisionBasis    string   `json:"decision_basis"`
	AccessDecisionID string   `json:"access_decision_id"`
	PolicySetVersion string   `json:"policy_set_version"`
	Obligations      []string `json:"obligations"`
	ReasonCodes      []string `json:"reason_codes"`
	ExpiresAt        string   `json:"expires_at"`
}

// Decider is implemented by clients that can return the full authorization decision, for material actions whose
// evidence must record it (BR-17j). It is never cached: evidence must describe the decision made for THIS action.
type Decider interface {
	// Decide returns the PDP decision when the action is GRANTED; domain.ErrAuthorizationDenied when it is not;
	// domain.ErrAuthorizationServiceUnavailable (fail closed) when no usable decision could be obtained.
	Decide(ctx context.Context, principalID, legalEntityID, actionType string) (domain.AuthorityDecision, error)
}

// Decide implements Decider.
func (c *HTTPClient) Decide(ctx context.Context, principalID, legalEntityID, actionType string) (domain.AuthorityDecision, error) {
	out, err := c.authorizeLive(ctx, principalID, legalEntityID, actionType)
	if err != nil {
		return domain.AuthorityDecision{}, err
	}
	if out.DecisionOutcome != "GRANTED" {
		return domain.AuthorityDecision{}, domain.ErrAuthorizationDenied
	}
	// A grant without a decision id cannot be evidenced: treat it as an unusable response, fail closed.
	if out.AccessDecisionID == "" {
		c.log.Error("authorization-svc granted without a decision id - failing closed", zap.String("action_type", actionType))
		return domain.AuthorityDecision{}, domain.ErrAuthorizationServiceUnavailable
	}
	d := domain.AuthorityDecision{
		DecisionID: out.AccessDecisionID, DecisionBasis: out.DecisionBasis, PolicySetVersion: out.PolicySetVersion,
		Obligations: nonNilStrings(out.Obligations), ReasonCodes: nonNilStrings(out.ReasonCodes),
		DecidedAt: time.Now().UTC(),
	}
	if out.ExpiresAt != "" {
		t, perr := time.Parse(time.RFC3339, out.ExpiresAt)
		if perr != nil {
			return domain.AuthorityDecision{}, domain.ErrAuthorizationServiceUnavailable
		}
		t = t.UTC()
		d.ExpiresAt = &t
	}
	return d, nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func (c *HTTPClient) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	key := principalID + "|" + legalEntityID + "|" + actionType

	if decision, hit := c.lookupCache(key); hit {
		return decision
	}

	err := c.checkAllowedLive(ctx, principalID, legalEntityID, actionType)

	// Cache the decision itself (GRANTED or DENIED), never an unavailable
	// outcome — see the doc comment on decisionCacheTTL.
	if err == nil || errors.Is(err, domain.ErrAuthorizationDenied) {
		c.storeCache(key, err)
	}

	return err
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
func (c *HTTPClient) checkAllowedLive(ctx context.Context, principalID, legalEntityID, actionType string) error {
	out, err := c.authorizeLive(ctx, principalID, legalEntityID, actionType)
	if err != nil {
		return err
	}
	if out.DecisionOutcome != "GRANTED" {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// authorizeLive posts the authorize request and decodes the response; every transport or shape failure is
// ErrAuthorizationServiceUnavailable (fail closed).
func (c *HTTPClient) authorizeLive(ctx context.Context, principalID, legalEntityID, actionType string) (*authorizeResponse, error) {
	body, err := json.Marshal(authorizeRequest{PrincipalID: principalID, LegalEntityID: legalEntityID, ActionType: actionType})
	if err != nil {
		return nil, fmt.Errorf("marshal authorize request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/authorize", bytes.NewReader(body))
	if err != nil {
		return nil, domain.ErrAuthorizationServiceUnavailable
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("authorization-svc unreachable - failing closed",
			zap.String("principal_id", principalID), zap.String("action_type", actionType), zap.Error(err))
		return nil, domain.ErrAuthorizationServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		c.log.Error("unexpected response from authorization-svc - failing closed",
			zap.Int("status", resp.StatusCode), zap.ByteString("body", respBody))
		return nil, domain.ErrAuthorizationServiceUnavailable
	}

	var out authorizeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, domain.ErrAuthorizationServiceUnavailable
	}
	return &out, nil
}
