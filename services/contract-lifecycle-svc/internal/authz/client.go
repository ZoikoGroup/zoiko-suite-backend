package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	svcenvelope "zoiko.io/contract-lifecycle-svc/internal/envelope"
)

// Sentinel errors returned by CheckAllowed. Callers must fail closed: any
// error from CheckAllowed (denial or unavailability) means the caller must
// refuse the write.
var (
	// ErrAuthorizationDenied is returned when authorization-svc explicitly
	// denies the requested action.
	ErrAuthorizationDenied = errors.New("authorization denied")
	// ErrAuthzServiceUnavailable is returned when authorization-svc cannot be
	// reached, times out, or returns a non-200 response. Callers must treat
	// this the same as a denial (fail closed).
	ErrAuthzServiceUnavailable = errors.New("authorization service unavailable")
)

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

// Client calls the Authorization Service to check permissions.
type Client struct {
	httpClient *http.Client
	baseURL    string

	cacheMu     sync.Mutex
	cache       map[string]cachedDecision
	cacheWrites int
}

// NewClient creates a new authorization client.
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{Timeout: 5 * time.Second},
		cache:      make(map[string]cachedDecision),
	}
}

// NewClientWithHTTPClient is NewClient but with a caller-supplied
// *http.Client — used for the mTLS pilot, where the client's Transport
// already carries this service's leaf certificate and trusts
// authorization-svc's CA (see internal/mtls.NewClientHTTPClient).
func NewClientWithHTTPClient(baseURL string, httpClient *http.Client) *Client {
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: httpClient,
		cache:      make(map[string]cachedDecision),
	}
}

type checkAllowedRequest struct {
	PrincipalID   string `json:"principal_id"`
	LegalEntityID string `json:"legal_entity_id"`
	ActionType    string `json:"action_type"`
}

type checkAllowedResponse struct {
	DecisionOutcome string `json:"decision_outcome"`
}

func (c *Client) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	key := principalID + "|" + legalEntityID + "|" + actionType

	if decision, hit := c.lookupCache(key); hit {
		return decision
	}

	err := c.checkAllowedLive(ctx, principalID, legalEntityID, actionType)

	// Cache the decision itself (GRANTED or DENIED), never an unavailable
	// outcome — see the doc comment on decisionCacheTTL.
	if err == nil || errors.Is(err, ErrAuthorizationDenied) {
		c.storeCache(key, err)
	}

	return err
}

// lookupCache returns the cached decision for key and whether it is still
// within decisionCacheTTL. An expired entry is evicted on read.
func (c *Client) lookupCache(key string) (error, bool) {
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
func (c *Client) storeCache(key string, decision error) {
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
func (c *Client) checkAllowedLive(ctx context.Context, principalID, legalEntityID, actionType string) error {
	reqBody, err := json.Marshal(checkAllowedRequest{
		PrincipalID:   principalID,
		LegalEntityID: legalEntityID,
		ActionType:    actionType,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/authorize", bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	// authorization-svc's resolveTenantScope prefers the verified X-Tenant-Id
	// header over the request body, and — per its own doc comment — silently
	// narrows to global-only SoD rules when neither is present, rather than
	// refusing. Forwarding it here is what makes this tenant's
	// segregation-of-duties rules actually apply to decisions made through
	// this service, not just the globally-applicable ones. Same defect,
	// same fix as board-resolutions-svc (and, per that client's own
	// comment, HR and notification services before it).
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)

	authzRequestID := middleware.GetReqID(ctx)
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
	req.Header.Set("Idempotency-Key", authzRequestID+":"+actionType)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// Transport failure — fail closed.
		return ErrAuthzServiceUnavailable
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		// Ambiguous/unexpected response — fail closed.
		return ErrAuthzServiceUnavailable
	}

	var res checkAllowedResponse
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return ErrAuthzServiceUnavailable
	}

	if res.DecisionOutcome != "GRANTED" {
		return ErrAuthorizationDenied
	}
	return nil
}

// SignerDeniedError is returned by CheckSignerAuthority when authorization-svc
// refuses. It names the basis so the gate can tell the caller why — an exceeded
// authority limit reads differently from a missing CONTRACT_SIGN grant.
type SignerDeniedError struct {
	Basis       string
	ReasonCodes []string
}

func (e *SignerDeniedError) Error() string {
	if e.Basis == "" {
		return ErrAuthorizationDenied.Error()
	}
	return ErrAuthorizationDenied.Error() + ": " + e.Basis
}

// Unwrap lets errors.Is(err, ErrAuthorizationDenied) match.
func (e *SignerDeniedError) Unwrap() error { return ErrAuthorizationDenied }

// ActionContractSign is the action the named signatory must hold.
const ActionContractSign = "CONTRACT_SIGN"

// signerAuthorityType names the authority limit a contract signature is judged
// against. A limit whose authority_type is empty or "*" applies to it as well.
const signerAuthorityType = "contract.sign"

type signerAuthorizeRequest struct {
	PrincipalID   string            `json:"principal_id"`
	LegalEntityID string            `json:"legal_entity_id"`
	ActionType    string            `json:"action_type"`
	Attributes    map[string]string `json:"attributes"`
}

type signerAuthorizeResponse struct {
	DecisionOutcome string   `json:"decision_outcome"`
	DecisionBasis   string   `json:"decision_basis"`
	ReasonCodes     []string `json:"reason_codes"`
}

// CheckSignerAuthority asks authorization-svc whether signatoryID may sign a
// contract worth amount in currency for the legal entity: the principal must hold
// CONTRACT_SIGN there, and the amount is judged against the principal's
// authority limits. With requireLimit, a principal with no applicable limit is
// refused (authority_limit_required), so a signatory is never "authorized" by
// the mere absence of a limit.
//
// It is the signatory who is evaluated, not the caller recording the execution.
// The result is never cached: the amount is part of the decision, and signing
// is rare enough that a live answer costs nothing that matters.
//
// Any failure to get a clear answer returns ErrAuthzServiceUnavailable.
func (c *Client) CheckSignerAuthority(ctx context.Context, signatoryID, legalEntityID string, amount float64, currency string, requireLimit bool) error {
	attrs := map[string]string{
		"amount":         strconv.FormatFloat(amount, 'f', -1, 64),
		"currency":       currency,
		"authority_type": signerAuthorityType,
	}
	if requireLimit {
		attrs["authority_limit_required"] = "true"
	}
	body, err := json.Marshal(signerAuthorizeRequest{
		PrincipalID:   signatoryID,
		LegalEntityID: legalEntityID,
		ActionType:    ActionContractSign,
		Attributes:    attrs,
	})
	if err != nil {
		return ErrAuthzServiceUnavailable
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/authorize", bytes.NewReader(body))
	if err != nil {
		return ErrAuthzServiceUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	// Same as CheckAllowed: the evaluated principal is the header's too.
	// authorization-svc takes the subject from the body.
	req.Header.Set("X-Principal-Id", signatoryID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	requestID := middleware.GetReqID(ctx)
	sourceChannel := "system"
	if env, ok := svcenvelope.FromContext(ctx); ok {
		if env.TenantID != "" {
			req.Header.Set("X-Tenant-Id", env.TenantID)
		}
		if env.RequestID != "" {
			requestID = env.RequestID
		}
		if env.SourceChannel != "" {
			sourceChannel = string(env.SourceChannel)
		}
		if env.CorrelationID != "" {
			req.Header.Set("X-Correlation-ID", env.CorrelationID)
		}
	}
	req.Header.Set("X-Request-Id", requestID)
	req.Header.Set("X-Source-Channel", sourceChannel)
	req.Header.Set("Idempotency-Key", requestID+":"+ActionContractSign+":"+signatoryID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ErrAuthzServiceUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ErrAuthzServiceUnavailable
	}

	var res signerAuthorizeResponse
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return ErrAuthzServiceUnavailable
	}
	if res.DecisionOutcome != "GRANTED" {
		return &SignerDeniedError{Basis: res.DecisionBasis, ReasonCodes: res.ReasonCodes}
	}
	return nil
}
