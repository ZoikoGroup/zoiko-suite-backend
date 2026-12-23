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

	"zoiko.io/treasury-svc/internal/domain"
)

// Client is the narrow interface the handler depends on.
type Client interface {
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

// NewHTTPClient constructs an HTTPClient bound to baseURL.
func NewHTTPClient(baseURL string, log *zap.Logger) *HTTPClient {
	return &HTTPClient{
		baseURL: baseURL,
		log:     log,
		http:    &http.Client{Timeout: 2 * time.Second, Transport: newRetryTransport()},
		cache:   make(map[string]cachedDecision),
	}
}

// NewHTTPClientWithClient is NewHTTPClient but with a caller-supplied
// *http.Client — used for the mTLS pilot, where the client's Transport
// already carries this service's leaf certificate and trusts
// authorization-svc's CA (see internal/mtls.NewClientHTTPClient).
func NewHTTPClientWithClient(baseURL string, log *zap.Logger, httpClient *http.Client) *HTTPClient {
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
	DecisionOutcome string `json:"decision_outcome"`
}

func (c *HTTPClient) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	key := principalID + "|" + legalEntityID + "|" + actionType

	if decision, hit := c.lookupCache(key); hit {
		return decision
	}

	err := c.checkAllowedLive(ctx, principalID, legalEntityID, actionType)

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
// combinations doesn't grow the map unboundedly between reads of the same
// key.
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
	body, err := json.Marshal(authorizeRequest{PrincipalID: principalID, LegalEntityID: legalEntityID, ActionType: actionType})
	if err != nil {
		return fmt.Errorf("marshal authorize request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/authorize", bytes.NewReader(body))
	if err != nil {
		return domain.ErrAuthzServiceUnavailable
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("authorization-svc unreachable — failing closed",
			zap.String("principal_id", principalID), zap.String("action_type", actionType), zap.Error(err))
		return domain.ErrAuthzServiceUnavailable
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		c.log.Error("unexpected response from authorization-svc — failing closed",
			zap.Int("status", resp.StatusCode), zap.ByteString("body", respBody))
		return domain.ErrAuthzServiceUnavailable
	}

	var out authorizeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return domain.ErrAuthzServiceUnavailable
	}
	if out.DecisionOutcome != "GRANTED" {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// DecideSensitiveRead asks authorization-svc whether the principal may see
// an account's real number now (TR-14; BNK-01 "sensitive identifier access
// requires purpose + step-up/JIT policy"). Never cached: each read is its
// own recorded decision. It always asks for step-up (step_up_required), so
// authorization-svc compares the forwarded authentication age with its
// step-up policy; the purpose and the account go with it, and an approved
// just-in-time session when the caller has one.
//
// An unreachable authorization-svc, a non-200 or an answer without an
// outcome is ErrAuthzServiceUnavailable: the caller fails closed.
func (c *HTTPClient) DecideSensitiveRead(ctx context.Context, chk domain.SensitiveReadCheck) (*domain.SensitiveReadDecision, error) {
	body := map[string]any{
		"principal_id":    chk.PrincipalID,
		"legal_entity_id": chk.LegalEntityID,
		"action_type":     chk.ActionType,
		"attributes":      map[string]string{"step_up_required": "true", "purpose": chk.Purpose},
		"resource_type":   "bank_account",
		"resource_id":     chk.BankAccountID,
	}
	if chk.PrivilegedSessionID != "" {
		body["privileged_session_id"] = chk.PrivilegedSessionID
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal authorize request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/authorize", bytes.NewReader(raw))
	if err != nil {
		return nil, domain.ErrAuthzServiceUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	for h, v := range map[string]string{
		"X-Tenant-Id": chk.TenantID, "X-Principal-Id": chk.PrincipalID, "X-Legal-Entity-Id": chk.LegalEntityID,
		"X-Authn-Age-Seconds": chk.AuthnAgeSeconds, "X-Assurance-Level": chk.AssuranceLevel,
		"X-Purpose-Context": chk.Purpose, "X-Correlation-ID": chk.CorrelationID,
	} {
		if v != "" {
			req.Header.Set(h, v)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("authorization-svc unreachable for a sensitive read — failing closed", zap.Error(err))
		return nil, domain.ErrAuthzServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.log.Error("unexpected response from authorization-svc for a sensitive read — failing closed", zap.Int("status", resp.StatusCode))
		return nil, domain.ErrAuthzServiceUnavailable
	}
	var out struct {
		DecisionOutcome  string   `json:"decision_outcome"`
		AccessDecisionID string   `json:"access_decision_id"`
		ReasonCodes      []string `json:"reason_codes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.DecisionOutcome == "" {
		return nil, domain.ErrAuthzServiceUnavailable
	}
	return &domain.SensitiveReadDecision{Outcome: out.DecisionOutcome, AccessDecisionID: out.AccessDecisionID, ReasonCodes: out.ReasonCodes}, nil
}
