// Package authz confirms, via authorization-svc, that a principal may mutate
// the obligation register.
//
// This service shipped with NO authorization at all. Its config carried the
// comment "admin writes do not call Authorization Service yet — it doesn't
// exist. Deliberate, documented deferral matching policy-svc's and
// governance-decision-log-svc's precedent." Both halves of that are now stale:
// authorization-svc exists and is live on :8089, and both services cited as
// precedent have since been wired to it. What was left was an open write
// surface on a statutory compliance register — anything able to reach the port
// could raise an obligation, close one, or file against one.
//
// Fail-closed, like every other client on this platform: an unreachable
// authorization-svc REFUSES the mutation, it never silently permits it.
//
// Circuit breaker added per 03-microservices.md §17.7: "All inter-service
// calls must use circuit breakers, timeouts, retries, and dead-letter routing
// where applicable. A Tier 2 failure must not collapse a Tier 0 process."
package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-chi/chi/v5/middleware"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"

	"zoiko.io/obligations-svc/internal/circuitbreaker"
	"zoiko.io/obligations-svc/internal/domain"
	svcenvelope "zoiko.io/obligations-svc/internal/envelope"
)

// Client is the narrow interface the handler depends on.
type Client interface {
	// CheckAllowed returns nil only when authorization-svc explicitly GRANTS
	// actionType for principalID within legalEntityID.
	CheckAllowed(ctx context.Context, principalID, legalEntityID, tenantID, actionType, correlationID string) error
}

// The four mutating actions this service exposes. One action per route rather
// than a single blanket OBLIGATION_WRITE: closing an obligation and raising one
// are different authorities, and a register that cannot tell them apart cannot
// express "may record, may not close".
//
// ActionApplicabilityDecide is separate for the same reason and is the strongest
// of the four in practice: an applicability decision is the record of WHETHER a
// statutory obligation binds an entity at all, and everything downstream —
// filings, evidence, aging — is all derived from it. "May raise an obligation"
// and "may decide it does not apply" are emphatically not the same authority.
//
// Read actions for object-level authorization on GET endpoints.
const (
	ActionObligationCreate       = "OBLIGATION_CREATE"
	ActionObligationStatusUpdate = "OBLIGATION_STATUS_UPDATE"
	ActionFilingRequirementAdd   = "FILING_REQUIREMENT_CREATE"
	ActionApplicabilityDecide    = "APPLICABILITY_DECISION_RECORD"
	ActionObligationRead         = "OBLIGATION_READ"
	ActionFilingRequirementRead  = "FILING_REQUIREMENT_READ"
	ActionApplicabilityRead      = "APPLICABILITY_DECISION_READ"

	// 21 Oct 2026 completion pass (registered in access-control-svc 000021).
	ActionObligationUpdate           = "OBLIGATION_UPDATE"
	ActionFilingStatusUpdate         = "FILING_REQUIREMENT_STATUS_UPDATE"
	ActionObligationDefinitionManage = "OBLIGATION_DEFINITION_MANAGE"
	ActionObligationDefinitionRead   = "OBLIGATION_DEFINITION_READ"
	ActionObligationMappingManage    = "OBLIGATION_ENTITY_MAPPING_MANAGE"

	// R-001 WFC-05 deadline clocks (registered by access-control 000062).
	ActionClockCreate            = "OBLIGATION_CLOCK_CREATE"
	ActionClockSatisfy           = "OBLIGATION_CLOCK_SATISFY"
	ActionClockRecalculate       = "OBLIGATION_CLOCK_RECALCULATE"
	ActionClockWaive             = "OBLIGATION_CLOCK_WAIVE"
	ActionClockNotApplicable     = "OBLIGATION_CLOCK_NOT_APPLICABLE"
	ActionEscalationPolicyManage = "OBLIGATION_ESCALATION_POLICY_MANAGE"

	// PlatformScope is the legal-entity scope for tenant-wide actions (the
	// definition catalogue has no entity); authorization-svc resolves it to
	// the configured platform entity, within the caller's tenant.
	PlatformScope = "PLATFORM"
)

type HTTPClient struct {
	baseURL string
	http    *http.Client
	log     *zap.Logger
	breaker *circuitbreaker.CircuitBreaker
}

func NewHTTPClient(baseURL string, log *zap.Logger) *HTTPClient {
	return &HTTPClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 5 * time.Second},
		log:     log,
		breaker: circuitbreaker.NewCircuitBreaker("authorization-svc", circuitbreaker.DefaultConfig()),
	}
}

type authorizeRequest struct {
	PrincipalID   string `json:"principal_id"`
	LegalEntityID string `json:"legal_entity_id"`
	ActionType    string `json:"action_type"`
	// TenantID is the pre-header fallback authorization-svc's resolveTenantScope
	// still accepts. The X-Tenant-Id header set below is what its mandatory §4
	// envelope check actually looks for; this is sent alongside it so the two
	// calling conventions can never disagree about which tenant is asking.
	TenantID string `json:"tenant_id,omitempty"`
}

// authorizeResponse is the shape authorization-svc actually sends: it always
// answers 200 and signals the decision through decision_outcome
// ("GRANTED" | "DENIED"). There is no boolean field — a client that decoded one
// would read Go's zero value false for every request and deny everything, which
// is precisely how financial-close-svc lost its entire write surface.
type authorizeResponse struct {
	DecisionOutcome string `json:"decision_outcome"`
}

func (c *HTTPClient) CheckAllowed(ctx context.Context, principalID, legalEntityID, tenantID, actionType, correlationID string) error {
	body, err := json.Marshal(authorizeRequest{
		PrincipalID:   principalID,
		LegalEntityID: legalEntityID,
		ActionType:    actionType,
		TenantID:      tenantID,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/authorize", bytes.NewReader(body))
	if err != nil {
		return domain.ErrAuthorizationUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	if correlationID == "" {
		correlationID = uuid.NewString()
	}
	req.Header.Set("X-Correlation-ID", correlationID)
	// authorization-svc enforces its own §4 canonical input contract on every
	// route, including /v1/authorize, and this client used to send none of it:
	// only Content-Type and an optional X-Correlation-ID. tenant_id and
	// actor_subject_id (X-Tenant-Id / X-Principal-Id) missing answers 401 before
	// the request reaches RBAC evaluation at all; request_id, source_channel,
	// idempotency_key and (since this is a POST, so RequiredOnWrite promotes it)
	// legal_entity_id missing answers 400. Either way this client folded the
	// refusal into ErrAuthorizationUnavailable and obligations-svc failed
	// closed on it — every write was refused, on a caller who was in fact
	// authorized, because the internal call never identified itself.
	// tenant_id/legal_entity_id are also sent in the body for the pre-header
	// calling convention authorization-svc still accepts, but the headers are
	// what its envelope check actually looks for.
	if tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}
	if principalID != "" {
		req.Header.Set("X-Principal-Id", principalID)
	}
	if legalEntityID != "" {
		req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	}
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Source-Channel", "system")
	// Each authorization check is its own evaluation, not a resubmission of a
	// prior one, so it gets its own key rather than reusing the caller's —
	// reusing it would make an unrelated authorize call collide with the
	// material write's own idempotency record.
	req.Header.Set("Idempotency-Key", uuid.NewString())

	// authorization-svc's resolveTenantScope prefers the verified X-Tenant-Id
	// header over the request body, and — per its own doc comment — silently
	// narrows to global-only SoD rules when neither is present, rather than
	// refusing. Forwarding it here is what makes this tenant's
	// segregation-of-duties rules actually apply to decisions made through
	// this service, not just the globally-applicable ones. Same defect,
	// same fix as board-resolutions-svc.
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
		if correlationID == "" && env.CorrelationID != "" {
			req.Header.Set("X-Correlation-ID", env.CorrelationID)
		}
		if env.CausationID != "" {
			req.Header.Set("X-Causation-Id", env.CausationID)
		}
	}
	req.Header.Set("X-Request-Id", authzRequestID)
	req.Header.Set("X-Source-Channel", authzSourceChannel)
	req.Header.Set("Idempotency-Key", authzRequestID+":"+actionType)

	// Forward the caller's canonical envelope for downstream traceability,
	// and the verified identity envelope so authorization-svc attributes the
	// decision to the person (X-82i) and sees the authentication age.
	svcenvelope.ForwardTo(ctx, req)
	idenv.Forward(ctx, req)

	// Execute with circuit breaker. A DENIED decision is a healthy answer, not
	// a failure: it is carried out of the breaker in `denied`, so refusals
	// (a person without a grant opening a page) can never open the breaker and
	// fail every other caller's reads closed for its timeout.
	denied := false
	rejected := false
	err = c.breaker.Execute(ctx, func() error {
		resp, err := c.http.Do(req)
		if err != nil {
			c.log.Error("authorization-svc unreachable — failing closed",
				zap.String("principal_id", principalID),
				zap.String("action_type", actionType),
				zap.Error(err))
			return domain.ErrAuthorizationUnavailable
		}
		defer func() { _ = resp.Body.Close() }()

		// 403 is authorization-svc refusing the request itself (e.g.
		// tenant_scope_mismatch: the legal entity is outside the caller's
		// tenant). It is a refusal, not an outage: answered as a denial and
		// kept out of the breaker, or five requests naming a foreign entity
		// failed every caller's reads closed for 30 s (live test 17 Dec 2026).
		if resp.StatusCode == http.StatusForbidden {
			c.log.Warn("authorization-svc refused the request (403) — treated as a denial",
				zap.String("principal_id", principalID),
				zap.String("action_type", actionType),
				zap.String("legal_entity_id", legalEntityID))
			denied = true
			return nil
		}
		// Any other 4xx but 429 is authorization-svc rejecting this one request
		// (400: a legal_entity_id that is not a UUID). This request still fails
		// closed, but the answer says nothing about the service's health, so it
		// is kept out of the breaker: five requests with
		// ?legal_entity_id=not-a-uuid failed every caller's reads and writes
		// closed for 30 s (live test 21 Dec 2026).
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			c.log.Warn("authorization-svc rejected the request — failing this request closed",
				zap.Int("status", resp.StatusCode),
				zap.String("principal_id", principalID),
				zap.String("action_type", actionType),
				zap.String("legal_entity_id", legalEntityID))
			rejected = true
			return nil
		}
		if resp.StatusCode != http.StatusOK {
			return domain.ErrAuthorizationUnavailable
		}

		var out authorizeResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return domain.ErrAuthorizationUnavailable
		}

		switch out.DecisionOutcome {
		case "GRANTED":
			return nil
		case "DENIED":
			denied = true
			return nil
		default:
			// Includes the empty string — the zero value, which is what a renamed
			// field or a changed envelope produces. Refused as an unusable answer
			// rather than reported as a denial, because it is not a decision this
			// service was given.
			return fmt.Errorf("%w: unrecognised decision_outcome %q",
				domain.ErrAuthorizationUnavailable, out.DecisionOutcome)
		}
	})

	if errors.Is(err, circuitbreaker.ErrCircuitOpen) {
		c.log.Error("circuit breaker open for authorization-svc — failing closed",
			zap.String("principal_id", principalID),
			zap.String("action_type", actionType),
			zap.String("breaker_state", c.breaker.GetState().String()),
		)
		return domain.ErrAuthorizationUnavailable
	}
	if err == nil && denied {
		return domain.ErrAuthorizationDenied
	}
	if err == nil && rejected {
		return domain.ErrAuthorizationUnavailable
	}

	return err
}
