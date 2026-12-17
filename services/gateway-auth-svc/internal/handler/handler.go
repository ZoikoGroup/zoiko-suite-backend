// Package handler implements the ForwardAuth endpoint Traefik calls before
// routing any gated request to a backend service.
package handler

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
	idenv "zoiko.io/identity-envelope"

	"zoiko.io/gateway-auth-svc/internal/admission"
	"zoiko.io/gateway-auth-svc/internal/carta"
	"zoiko.io/gateway-auth-svc/internal/breaker"
	"zoiko.io/gateway-auth-svc/internal/commercial"
	"zoiko.io/gateway-auth-svc/internal/config"
	"zoiko.io/gateway-auth-svc/internal/jwks"
	"zoiko.io/gateway-auth-svc/internal/siem"
	"zoiko.io/gateway-auth-svc/internal/tenantctx"
)

type Handler struct {
	cfg      *config.Config
	jwks     *jwks.Client
	carta    *carta.Client
	siem     *siem.Client
	tenant   *tenantctx.Resolver
	commercial *commercial.Client
	exchanger  *idenv.Exchanger
	log      *zap.Logger

	// adm and rec are the INT-01 admission controls and the bounded record of
	// refusals. rec is never nil; adm is the zero value (admit everything)
	// until UseAdmission.
	adm Admission
	rec *admission.Recorder

	// metrics is never nil — New installs nopMetrics.
	metrics DomainMetrics

	// revocation checks each verified envelope's session at
	// identity-context-svc (AU-01). Nil skips the check (ENV=local only).
	revocation *idenv.Revocation

	// authFailureLimiter throttles repeated authentication failures per client IP.
	authFailureLimiter *admission.Limiter
}

// DomainMetrics records the outcomes this service's HTTP metrics cannot
// express.
//
// /verify is a single route, so http_requests_total collapses every refusal
// into one bucket on one path: a missing bearer token (the gateway working as
// designed) is indistinguishable there from a JWKS outage (every login in the
// estate failing). Those need opposite responses, so the outcome has to be a
// label.
//
// Declared here, in the package that produces the events, rather than the
// handler importing internal/telemetry: that keeps handler tests free of a
// Prometheus registry, and stops a second registration of the same collector
// inside a test binary. internal/telemetry.Metrics satisfies it.
type DomainMetrics interface {
	// VerifyDecision records a terminal outcome of /verify. Values are
	// telemetry.Outcome* — see that package for what each one means.
	VerifyDecision(outcome string)
	// JWKSError records a key-retrieval failure by operation: "fetch"
	// (identity-context-svc unreachable) or "key_lookup" (kid not in the set).
	JWKSError(operation string)
	// TenantContext records a GOV-01 resolution outcome: resolved, stale,
	// denied, unavailable or disabled.
	TenantContext(outcome string)
	// CartaDecision records a continuous-risk decision, including the ALLOW
	// one that does not block and STEP_UP_MFA, which is enforced as 401
	// step_up_required (AU-23).
	CartaDecision(decision string)
	// ExchangeFailure records a token exchange failure for the given audience.
	ExchangeFailure(audience string)
	// BreakerState records an optional dependency's circuit-breaker state
	// (closed, open, half_open).
	BreakerState(dependency, state string)
}

// nopMetrics is the default, so a Handler built without metrics — every
// handler unit test — behaves identically and needs no wiring.
type nopMetrics struct{}

func (nopMetrics) VerifyDecision(string)     {}
func (nopMetrics) JWKSError(string)          {}
func (nopMetrics) TenantContext(string)      {}
func (nopMetrics) CartaDecision(string)      {}
func (nopMetrics) ExchangeFailure(string)    {}
func (nopMetrics) BreakerState(string, string) {}

// New builds the ForwardAuth handler. tenantResolver may be nil, which disables
// GOV-01 context resolution — see config.TenantRegistryURL.
func New(
	cfg *config.Config,
	jwksClient *jwks.Client,
	cartaClient *carta.Client,
	siemClient *siem.Client,
	tenantResolver *tenantctx.Resolver,
	log *zap.Logger,
) *Handler {
	var exchanger *idenv.Exchanger
	if cfg.IdentityTokenExchangeURL != "" && cfg.IdentityTokenExchangeClientID != "" && cfg.IdentityTokenExchangeClientSecret != "" {
		exchanger = idenv.NewExchanger(
			cfg.IdentityTokenExchangeURL,
			cfg.IdentityTokenExchangeClientID,
			cfg.IdentityTokenExchangeClientSecret,
			nil, // use default 5s HTTP client
		)
	}
	h := &Handler{
		cfg:         cfg,
		jwks:        jwksClient,
		carta:       cartaClient,
		siem:        siemClient,
		tenant:      tenantResolver,
		commercial:  commercial.NewWithExchanger(cfg.CommercialAccountServiceURL, exchanger),
		exchanger:   exchanger,
		log:         log,
		metrics:     nopMetrics{},
		rec:         admission.NewRecorder(1024, 0, nil),
		authFailureLimiter: admission.NewLimiter(cfg.RateAuthFailurePerSecond, cfg.RateAuthFailureBurst, 65536, nil),
	}
	if cfg.DependencyBreakerFailures > 0 && cfg.DependencyBreakerCooldown > 0 {
		h.commercial = h.commercial.WithBreaker(cfg.DependencyBreakerFailures, cfg.DependencyBreakerCooldown)
	}
	h.watchBreaker("carta-svc", cartaClient.Breaker())
	h.watchBreaker("commercial-account-svc", h.commercial.Breaker())
	return h
}

// watchBreaker logs and counts an optional dependency's breaker transitions.
// Open is a warning: for carta-svc it means every material write is refused
// until the cooldown ends (AU-23 fails closed), without waiting for a timeout.
func (h *Handler) watchBreaker(dependency string, b *breaker.Breaker) {
	if b == nil {
		return
	}
	b.OnChange(func(state string) {
		if state == breaker.Open {
			h.log.Warn("dependency not answering — skipping it until the cooldown ends",
				zap.String("dependency", dependency), zap.Duration("retry_after", b.RetryAfter()))
		} else {
			h.log.Info("dependency breaker state changed", zap.String("dependency", dependency), zap.String("state", state))
		}
		h.metrics.BreakerState(dependency, state)
	})
}

// UseMetrics attaches a domain metrics recorder. Separate from New so the
// existing constructor signature — and every caller and test of it — is
// unchanged.
func (h *Handler) UseMetrics(m DomainMetrics) *Handler {
	if m != nil {
		h.metrics = m
	}
	return h
}

// Exchanger returns the configured token exchanger, for outbound calls that
// need audience exchange (AU-12 / GW-5). Nil if not configured.
func (h *Handler) Exchanger() *idenv.Exchanger { return h.exchanger }

// UseRevocation makes /verify refuse an envelope whose session has ended. A
// logout used to leave the envelope passing the edge until it expired (Auth
// audit AU-01: revocation "must not wait for cache/token expiry").
func (h *Handler) UseRevocation(r *idenv.Revocation) *Handler {
	h.revocation = r
	return h
}

// envelopeClaims mirrors only the fields this gateway needs to propagate
// downstream. The full IdentityContextEnvelope shape is owned by
// identity-context-svc — this service reads a signed token, it never mints
// one.
type envelopeClaims struct {
	Principal struct {
		PrincipalID string `json:"principal_id"`
	} `json:"principal"`
	TenantID      string `json:"tenant_id"`
	LegalEntityID string `json:"legal_entity_id"`
	CorrelationID string `json:"correlation_id"`

	// SourceChannel is GOV-01 §4's server-resolved channel, set by
	// identity-context-svc when it could establish it (a verified client
	// mapping or the principal's own type) and empty when only an assertion
	// was available. Stamped as X-Source-Channel (S1-B1).
	SourceChannel string `json:"source_channel"`

	// SupportContextID is present only on a session identity-context-svc
	// issued under a VERIFIED support elevation.
	SupportContextID string `json:"support_context_id"`

	// SessionTrustPosture.MFAVerified is the authentication assurance the
	// session was issued with. A pointer so an envelope without the claim
	// asserts nothing, rather than "single factor".
	SessionTrustPosture struct {
		MFAVerified      *bool  `json:"mfa_verified"`
		SessionContextID string `json:"session_context_id"`
	} `json:"session_trust_posture"`

	// AuthTime is when the person last authenticated (OIDC auth_time, Unix
	// seconds): the password login or a later TOTP step-up. NOT iat, which is
	// when the envelope was minted and moves on every re-resolve. Zero when the
	// envelope predates the claim, in which case no age is asserted.
	AuthTime int64 `json:"auth_time"`

	// SID is the login session the envelope descends from (OIDC sid).
	SID string `json:"sid"`

	jwt.RegisteredClaims
}

// maxAuthTimeSkew is how far in the future an auth_time may be before it is
// treated as unknown rather than as a fresh login. The signature proves
// identity-context-svc minted it; a clock ahead of ours must still never make a
// login look more recent than "now".
const maxAuthTimeSkew = time.Minute

// Source-channel provenance, on X-Source-Channel-Basis.
const (
	// channelVerified: X-Source-Channel came from the signed envelope.
	channelVerified = "verified"
	// channelAsserted: the envelope named no channel, so the caller's own
	// X-Source-Channel is passed on, labelled as the assertion it is.
	channelAsserted = "asserted"
)

// Assurance levels, on X-Assurance-Level.
const (
	assuranceMFA          = "MFA"
	assuranceSingleFactor = "SINGLE_FACTOR"
)

// Verify is called by Traefik's ForwardAuth middleware on every gated
// request. A 2xx response grants access and its headers are copied into the
// forwarded request (see authResponseHeaders in docker-compose.yml); any
// other status is returned to the client verbatim — fail-closed, the
// protected backend never sees an unverified request.
func (h *Handler) Verify(w http.ResponseWriter, r *http.Request) {
	rc := h.requestContext(r)
	release, admitted := h.admit(w, r, rc)
	if !admitted {
		return
	}
	defer release()

	rawToken, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		h.refuseAuth(w, r, rc, outcomeNoToken, "a bearer credential is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	claims := &envelopeClaims{}
	_, err := jwt.ParseWithClaims(rawToken, claims, func(tok *jwt.Token) (any, error) {
		if _, ok := tok.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, errors.New("unexpected signing method")
		}
		kid, ok := tok.Header["kid"].(string)
		if !ok || kid == "" {
			return nil, errors.New("token missing kid header")
		}
		return h.jwks.PublicKey(ctx, kid)
	},
		jwt.WithExpirationRequired(),
		jwt.WithIssuer(h.cfg.ExpectedIssuer),
		jwt.WithAudience(h.cfg.ExpectedAudience),
	)
	if err != nil {
		// A JWKS failure is NOT a bad token, and conflating them is how a
		// total identity-context-svc outage reads as a wave of users
		// presenting invalid credentials. The response stays 401 either way —
		// the caller genuinely cannot be verified — but the signal does not.
		switch {
		case errors.Is(err, jwks.ErrUnavailable):
			h.metrics.JWKSError("fetch")
		case errors.Is(err, jwks.ErrKeyNotFound):
			h.metrics.JWKSError("key_lookup")
		}
		// Rate-limit repeated auth failures per client, keyed like every other
		// quota on the address without its port (it was keyed on clientIP, whose
		// RemoteAddr fallback carries the connection's ephemeral port, so each new
		// connection got a fresh bucket). refuse() counts the outcome.
		if h.authFailureLimiter != nil && h.authFailureLimiter.Enabled() {
			if ok, retryAfter := h.authFailureLimiter.Allow(rc.clientKey); !ok {
				h.refuse(w, r, rc, refusal{
					outcome: outcomeRateLimited, code: "rate_limited", status: http.StatusTooManyRequests,
					detail: "too many authentication failures", retryable: true, retryAfter: ceilSeconds(retryAfter),
				})
				return
			}
		}
		h.log.Info("gateway rejected request",
			zap.Error(err),
			zap.String("forwarded_uri", r.Header.Get("X-Forwarded-Uri")),
		)
		h.refuseAuth(w, r, rc, outcomeInvalidToken, "the credential could not be verified")
		return
	}

	if claims.Principal.PrincipalID == "" || claims.TenantID == "" {
		// The signature verified, so this is identity-context-svc minting an
		// envelope without a principal or a tenant — an upstream defect, not a
		// caller one, and worth its own label so it is not buried among
		// ordinary bad tokens.
		h.log.Error("verified token carries incomplete claims",
			zap.String("principal_id", claims.Principal.PrincipalID),
			zap.String("tenant_id", claims.TenantID),
			zap.String("forwarded_uri", r.Header.Get("X-Forwarded-Uri")),
		)
		// Rate-limit repeated auth failures per client, keyed like every other
		// quota on the address without its port (it was keyed on clientIP, whose
		// RemoteAddr fallback carries the connection's ephemeral port, so each new
		// connection got a fresh bucket). refuse() counts the outcome.
		if h.authFailureLimiter != nil && h.authFailureLimiter.Enabled() {
			if ok, retryAfter := h.authFailureLimiter.Allow(rc.clientKey); !ok {
				h.refuse(w, r, rc, refusal{
					outcome: outcomeRateLimited, code: "rate_limited", status: http.StatusTooManyRequests,
					detail: "too many authentication failures", retryable: true, retryAfter: ceilSeconds(retryAfter),
				})
				return
			}
		}
		h.refuseAuth(w, r, rc, outcomeIncompleteClaims, "the credential could not be verified")
		return
	}

	// The token has named a tenant and a principal: from here refusals are
	// evidenced against them, and the tenant quota applies. It runs before the
	// CARTA and registry calls so a tenant over its quota cannot spend those
	// services' capacity.
	rc.tenantID, rc.principalID = claims.TenantID, claims.Principal.PrincipalID
	if !h.admitTenant(w, r, rc) {
		return
	}

	// AU-01: the envelope verified, but its session may have ended since it
	// was minted. Asked of identity-context-svc (cached for the revocation
	// TTL), before anything is forwarded.
	if !h.sessionLive(ctx, w, r, rc, rawToken, claims) {
		return
	}

	// Token/hostname tenant mismatch defense — GTRM decision doc §6.2/§11
	// (acceptance test O), which explicitly assigns this check to the
	// application layer, not the router: "the app must reject a session
	// token whose tenant/workspace claim ≠ hostname-resolved tenant."
	//
	// X-Zoiko-Resolved-Tenant-Id is set by GTRM's per-tenant Traefik context
	// middleware AFTER stripping any externally-supplied copy of the same
	// header (see gtrm/compiler/emit.go's untrustedInboundHeaders) — a
	// client cannot forge it, only Traefik's own middleware chain can. When
	// present, it is the canonical tenant_id the caller's HOSTNAME resolved
	// to; if a validly-signed token nonetheless claims a different tenant,
	// this is exactly the spoofing shape doc §6.2 names (a token minted for
	// tenant A presented against tenant B's hostname) and must be rejected
	// even though the token itself verified correctly.
	//
	// The header is only present for requests GTRM's per-tenant routers have
	// resolved — today that's the GTRM Phase 1 proof slice, not yet every
	// backend service's router. Its absence is not itself suspicious: it
	// means this particular route hasn't been onboarded onto GTRM-resolved
	// routing yet, so no comparison is made (an honest, not a fabricated,
	// pass).
	if resolvedTenantID := r.Header.Get("X-Zoiko-Resolved-Tenant-Id"); resolvedTenantID != "" && resolvedTenantID != claims.TenantID {
		h.log.Warn("token/hostname tenant mismatch — rejecting",
			zap.String("token_tenant_id", claims.TenantID),
			zap.String("resolved_tenant_id", resolvedTenantID),
			zap.String("forwarded_uri", r.Header.Get("X-Forwarded-Uri")),
		)
		// Streamed, not just logged. This is the only refusal in this service
		// that is evidence of an ATTACK rather than of a misconfiguration — a
		// validly-signed token for tenant A presented against tenant B's
		// hostname is token theft or replay, not a user mistake. It was
		// reaching a log line and nothing else, while strictly less serious
		// events (every CARTA decision, every tenant-context denial) were
		// already streaming to SIEM. Critical, because by construction the
		// token itself verified: whoever sent it holds valid credentials.
		h.siem.Stream(ctx, claims.TenantID, "auth.tenant_hostname_mismatch", siem.SeverityCritical,
			"token for tenant "+claims.TenantID+" presented against hostname-resolved tenant "+resolvedTenantID+
				" by principal "+claims.Principal.PrincipalID)
		h.refuse(w, r, rc, refusal{
			outcome: outcomeTenantHostnameMismatch, code: "context_invalid", status: http.StatusForbidden,
			detail: "token tenant does not match the hostname-resolved tenant", severity: siem.SeverityCritical, dedicated: true,
		})
		return
	}

	// GOV-01 (ZS-SVC-A-001 §4): resolve the authoritative tenant and operating
	// Resolved BEFORE the risk assessment since 15 Dec 2026: carta-svc scores
	// off-hours access, and "off hours" is the tenant's, not UTC's — the
	// registry's timezone is the only place the gateway learns it. It also
	// means an unknown or suspended tenant is refused without spending a
	// carta-svc call.
	//
	// context before business processing begins. A valid token proves who is
	// asking; it does not prove the tenant may transact, nor that the entity
	// named in the token belongs to that tenant. The registry owns both facts.
	//
	// Skipped entirely when unconfigured — see config.TenantRegistryURL.
	resolved, err := h.tenant.Resolve(ctx,
		claims.TenantID, claims.LegalEntityID, materialWrite(originalMethod(r)))
	if err != nil {
		h.denyResolution(w, r, rc, claims, err)
		return
	}

	// Continuous session-risk assessment (Doc 05 §3.11) — JWT verification
	// above only proves the token was validly issued; this asks whether THIS
	// request, right now, looks risky. A nil assessment means carta-svc is
	// unconfigured or unreachable: that degrades to "not scored," never to a
	// forced deny, since CARTA is an additive signal on top of the
	// already-fail-closed JWT check, not a replacement for it.
	// The method is the forwarded request's (X-Forwarded-Method): the outer
	// call is always a GET from the console's diagnostic, so r.Method recorded
	// every write as "GET ..." in carta-svc's assessments. The timezone is the
	// tenant's (registry), so off-hours means the tenant's night; empty when
	// resolution is off, which scores in UTC as before.
	assessment := h.carta.Evaluate(ctx,
		claims.Principal.PrincipalID, claims.TenantID, claims.LegalEntityID,
		h.clientIP(r), originalMethod(r)+" "+r.Header.Get("X-Forwarded-Uri"), resolved.Timezone,
		// No resource-classification registry exists on this platform yet
		// (see docs/architecture/full-architecture-gap-analysis.md #16) —
		// CARTA_RESOURCE_SENSITIVITY is an explicit, honestly-labeled
		// placeholder floor, not a real per-resource sensitivity lookup.
		h.cfg.CartaResourceSensitivity,
	)

	// AU-23 (decision 21 Oct 2026): carta-svc configured but silent fails
	// closed on a material write and open on a read. It used to fail open for
	// everything, so an outage of the risk engine removed the control.
	if assessment == nil && h.carta.Enabled() && materialWrite(originalMethod(r)) {
		h.refuse(w, r, rc, refusal{
			outcome: outcomeCartaUnavailable, code: "auth_denied", status: http.StatusServiceUnavailable,
			detail: "continuous risk assessment unavailable", retryable: true,
			// The rest of the breaker's cooldown when carta-svc is being skipped,
			// else a short default: retryable refusals say when to retry.
			retryAfter: ceilSeconds(h.carta.RetryAfter()),
		})
		return
	}

	if assessment != nil {
		// Counted before the branch, so ALLOW and STEP_UP_MFA are visible too.
		h.metrics.CartaDecision(string(assessment.Decision))
	}

	if assessment != nil && assessment.Decision != carta.DecisionAllow {
		h.log.Warn("carta flagged this request",
			zap.String("principal_id", claims.Principal.PrincipalID),
			zap.String("decision", string(assessment.Decision)),
			zap.String("risk_level", assessment.RiskLevel),
			zap.Float64("trust_score", assessment.TrustScore),
			zap.Strings("risk_factors", assessment.RiskFactors),
		)
		h.siem.Stream(ctx, claims.TenantID, "session_risk."+strings.ToLower(string(assessment.Decision)),
			severityFor(assessment.Decision),
			"CARTA flagged principal "+claims.Principal.PrincipalID+": "+string(assessment.Decision))

		// Every answer except ALLOW blocks. STEP_UP_MFA blocks because no
		// step-up factor exists anywhere in the estate to satisfy it, and
		// letting it pass answers the risk engine's "not like this" with yes.
		// The test is "not ALLOW" rather than a list of the blocking values
		// on purpose: a list lets through any decision it does not name — a
		// value carta-svc adds later, or an empty one from a reply that
		// parsed but carried no decision — and CARTA having answered is not
		// the unreachable case that Evaluate deliberately fails open on.
		// STEP_UP_MFA: a TOTP step-up now exists (identity-context-svc), so the
		// answer is 401 step_up_required, which the console turns into a
		// step-up and a retry, not a hard 403 (AU-23).
		// X-Carta-Decision is set on these two refusals and nowhere else, so it
		// is never attributed to a refusal the risk engine did not make.
		if assessment.Decision == carta.DecisionStepUpMFA {
			h.refuse(w, r, rc, refusal{
				outcome: outcomeStepUpRequired, code: "auth_denied", status: http.StatusUnauthorized,
				detail: "step-up authentication required", severity: severityFor(assessment.Decision), dedicated: true,
				headers: [][2]string{
					{"X-Carta-Decision", string(carta.DecisionStepUpMFA)},
					// RFC 9470: authenticate again with a second factor and retry.
					{"WWW-Authenticate", `Bearer error="insufficient_user_authentication", error_description="step-up authentication required"`},
				},
			})
			return
		}
		h.refuse(w, r, rc, refusal{
			outcome: outcomeCartaBlocked, code: "auth_denied", status: http.StatusForbidden,
			detail: "access denied by continuous risk assessment", severity: severityFor(assessment.Decision), dedicated: true,
			headers: [][2]string{{"X-Carta-Decision", string(assessment.Decision)}},
		})
		return
	}

	// ZS-SEC-001 §8 / D1-5d: residency gate. Compare the tenant's effective
	// residency policy against the edge-resolved region (X-Zoiko-Resolved-Region
	// from GTRM's per-tenant middleware). On a material write with a STRICT
	// policy whose region disagrees, refuse. Unknown policy on a write fails
	// closed. Reads are never blocked. Unconfigured tenant registry skips the
	// gate entirely.
	if h.tenant.Enabled() && materialWrite(originalMethod(r)) {
		if !h.checkResidency(ctx, w, r, rc, claims, &resolved) {
			return
		}
	}

	// S3-D1 / GW-3: commercial plan and org unit lookup.
	// Best-effort call to commercial-account-svc; failure omits the headers
	// rather than failing the request. The headers are stripped from clients
	// at the edge (GTRM strip lists, compose authResponseHeaders).
	if h.commercial.Enabled() {
		plan, orgUnit, err := h.commercial.GetCommercialPlan(ctx, claims.TenantID)
		if err == nil {
			setIfPresent(w, "X-Commercial-Plan", plan)
			setIfPresent(w, "X-Org-Unit-Id", orgUnit)
		}
		// On ErrNotFound or ErrUnavailable we simply omit the headers —
		// the spec says "an unknown commercial plan omits the header".
	}

	w.Header().Set("X-Principal-Id", claims.Principal.PrincipalID)
	w.Header().Set("X-Tenant-Id", claims.TenantID)
	w.Header().Set("X-Legal-Entity-Id", claims.LegalEntityID)
	if claims.CorrelationID != "" {
		w.Header().Set("X-Correlation-Id", claims.CorrelationID)
	}
	setSessionContext(w, r, claims)

	// Server-resolved context, forwarded so backends read authoritative values
	// instead of the caller's assertions (§5 provenance class S: "client may
	// request context but cannot override result"). These names match the
	// envelope's own header constants, so a backend picks them up through the
	// parser it already runs — and Traefik overwrites whatever the client sent
	// under the same names, which is what makes the override real.
	//
	// Every header set here must also appear in the ForwardAuth middleware's
	// authResponseHeaders list, or Traefik drops it silently.
	if h.tenant.Enabled() {
		if resolved.Stale {
			h.metrics.TenantContext("stale")
		} else {
			h.metrics.TenantContext("resolved")
		}
		setIfPresent(w, "X-Jurisdiction-Context", resolved.JurisdictionContext)
		setIfPresent(w, "X-Timezone", resolved.Timezone)
		setIfPresent(w, "X-Residency-Policy-Id", resolved.ResidencyPolicyID)
		if resolved.Stale {
			// Named on the response so a backend can tell that its context came
			// from a cache the registry could not confirm. Only ever set on
			// non-material reads — writes never reach here on a stale context.
			w.Header().Set("X-Tenant-Context-Stale", "true")
		}
	} else {
		// Resolution is switched off for this deployment (TENANT_REGISTRY_URL
		// unset). Recorded rather than left blank so "no tenant-context series
		// at all" cannot be misread as "the resolver is failing silently".
		h.metrics.TenantContext("disabled")
	}

	// GW-5 / IAM-1 / AU-12: per-service audience exchange.
	// If the target route has a configured audience different from the edge
	// audience, exchange the token. Unknown protected routes fail closed.
	forwardedURI := r.Header.Get("X-Forwarded-Uri")
	if forwardedURI != "" && h.cfg.GatewayAudienceRoutes != nil {
		targetAudience := h.lookupAudience(forwardedURI)
		if targetAudience != "" && targetAudience != h.cfg.ExpectedAudience {
			// This route requires audience exchange. If no exchanger is configured, fail closed.
			if h.exchanger == nil {
				h.log.Error("audience exchange required but exchanger not configured",
					zap.String("target_audience", targetAudience),
					zap.String("forwarded_uri", forwardedURI),
				)
				h.metrics.ExchangeFailure(targetAudience)
				h.refuse(w, r, rc, refusal{
					outcome: outcomeTokenExchangeUnavailable, code: "auth_denied", status: http.StatusServiceUnavailable,
					detail: "audience exchange not configured", retryable: true, retryAfter: 5,
				})
				return
			}
			exchangedToken, err := h.exchanger.Exchange(ctx, rawToken, targetAudience)
			if err != nil {
				h.log.Error("token exchange failed",
					zap.String("target_audience", targetAudience),
					zap.String("forwarded_uri", forwardedURI),
					zap.Error(err),
				)
				h.metrics.ExchangeFailure(targetAudience)
				h.refuse(w, r, rc, refusal{
					outcome: outcomeTokenExchangeUnavailable, code: "auth_denied", status: http.StatusServiceUnavailable,
					detail: "token exchange failed", retryable: true, retryAfter: 5,
				})
				return
			}
			// Set the exchanged token in a header that Traefik forwards to the backend.
			// The backend's gate middleware must be configured to read this header.
			w.Header().Set("X-Identity-Envelope", exchangedToken)
			// Also set the target audience for debugging/observability.
			w.Header().Set("X-Token-Audience", targetAudience)
		}
	}

	h.metrics.VerifyDecision(outcomeAllowed)
	h.rec.Allowed(claims.TenantID)
	w.WriteHeader(http.StatusOK)
}

// setSessionContext forwards the session facts the signed envelope carries, in
// place of anything the caller wrote under the same names. Every header here
// is in authResponseHeaders, so Traefik deletes the client's copy and keeps
// only what this sets.
//
//   - X-Source-Channel (S1-B1, GOV-01 §4 "server-resolved source channel"):
//     identity-context-svc puts the verified channel on the envelope, and it
//     used to stop there — the edge passed the client's header through, so any
//     caller could claim "system" or "scheduled_job". The verified value now
//     wins. When the envelope names none, the caller's value is passed on, and
//     X-Source-Channel-Basis says which of the two a backend is reading.
//
//   - X-Assurance-Level: MFA or SINGLE_FACTOR, from the session's
//     mfa_verified. authorization-svc's step-up reads this header; through the
//     edge it was whatever the client sent.
//
//   - X-Support-Context-Id: only a support elevation identity-context-svc
//     verified at resolve time. Before, the edge stripped it outright, so no
//     backend could see that a request ran under one.
//
//   - X-Authn-Age-Seconds (Group 1 register R-2, ZS-IAM-001 §3
//     "Reauthentication age"): seconds since the envelope's auth_time, the
//     moment the person last authenticated. Never derived from iat, which is
//     when the envelope was minted and would overstate freshness on every
//     re-resolve. With no auth_time (an envelope minted before the claim), or
//     one more than maxAuthTimeSkew in the future, the header is not set: a
//     backend reads an absent age as unknown, which authorization-svc's
//     step-up treats as not recent. A client copy is always stripped (edge
//     lists), so the only age a backend ever sees is this one.
func setSessionContext(w http.ResponseWriter, r *http.Request, claims *envelopeClaims) {
	setAuthnAge(w, claims.AuthTime, time.Now())
	if ch := strings.TrimSpace(claims.SourceChannel); ch != "" {
		w.Header().Set("X-Source-Channel", ch)
		w.Header().Set("X-Source-Channel-Basis", channelVerified)
	} else if asserted := strings.TrimSpace(r.Header.Get("X-Source-Channel")); asserted != "" {
		w.Header().Set("X-Source-Channel", asserted)
		w.Header().Set("X-Source-Channel-Basis", channelAsserted)
	}
	if mfa := claims.SessionTrustPosture.MFAVerified; mfa != nil {
		if *mfa {
			w.Header().Set("X-Assurance-Level", assuranceMFA)
		} else {
			w.Header().Set("X-Assurance-Level", assuranceSingleFactor)
		}
	}
	setIfPresent(w, "X-Support-Context-Id", strings.TrimSpace(claims.SupportContextID))
}

func setIfPresent(w http.ResponseWriter, header, value string) {
	if value != "" {
		w.Header().Set(header, value)
	}
}

// originalMethod returns the method of the request Traefik is authorising.
//
// ForwardAuth replays the client's method onto /verify, but also sets
// X-Forwarded-Method; the header is preferred because it survives any proxy in
// front that normalises the probe itself.
func originalMethod(r *http.Request) string {
	if m := r.Header.Get("X-Forwarded-Method"); m != "" {
		return m
	}
	return r.Method
}

// materialWrite mirrors the envelope contract's own definition, so the gateway
// and the backends agree on which requests are state-changing. PUT and DELETE
// are included: they are idempotent at the HTTP level, not at the business one.
func materialWrite(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

// denyResolution answers a failed GOV-01 resolution.
//
// The two outcomes are deliberately different statuses. ErrDenied is a decision
// the registry made — the tenant is unknown, suspended, or the entity is not
// its own — and re-authenticating will not change it, so 403. ErrUnavailable is
// the absence of a decision; answering 403 would tell the caller it had been
// refused when in fact nothing could be determined, so 503 with Retry-After.
func (h *Handler) denyResolution(w http.ResponseWriter, r *http.Request, rc *reqCtx, claims *envelopeClaims, err error) {
	h.log.Warn("tenant context resolution failed",
		zap.Error(err),
		zap.String("principal_id", claims.Principal.PrincipalID),
		zap.String("tenant_id", claims.TenantID),
		zap.String("legal_entity_id", claims.LegalEntityID),
		zap.String("method", originalMethod(r)),
		zap.String("forwarded_uri", r.Header.Get("X-Forwarded-Uri")),
	)

	// Both branches name themselves on the response. Traefik returns an
	// unsuccessful ForwardAuth reply to the client verbatim — status, body and
	// headers — so this is what lets a console tell a GOV-01 refusal apart from
	// the backend service's own 403/503, which mean entirely different things
	// and have different fixes.
	if errors.Is(err, tenantctx.ErrUnavailable) {
		h.metrics.TenantContext("unavailable")
		// Fail closed, and say why: no fallback to a global or default tenant,
		// and no proceeding on a context nobody could confirm.
		h.refuse(w, r, rc, refusal{
			outcome: outcomeTenantContextUnresolved, code: "context_invalid",
			status: http.StatusServiceUnavailable, detail: "tenant context could not be resolved",
			retryable: true, retryAfter: 5, severity: siem.SeverityHigh,
			headers: [][2]string{{"X-Tenant-Context", "unresolved"}},
		})
		return
	}

	h.metrics.TenantContext("denied")
	h.siem.Stream(r.Context(), claims.TenantID, "tenant_context.denied", siem.SeverityHigh,
		"tenant context denied for principal "+claims.Principal.PrincipalID)
	h.refuse(w, r, rc, refusal{
		outcome: outcomeTenantContextDenied, code: "context_invalid", status: http.StatusForbidden,
		detail: "tenant context denied", severity: siem.SeverityHigh, dedicated: true,
		headers: [][2]string{{"X-Tenant-Context", "denied"}},
	})
}

func severityFor(d carta.Decision) siem.Severity {
	switch d {
	case carta.DecisionDeny:
		return siem.SeverityCritical
	case carta.DecisionIsolate:
		return siem.SeverityHigh
	case carta.DecisionStepUpMFA:
		return siem.SeverityMedium
	default:
		return siem.SeverityLow
	}
}

// checkResidency enforces the tenant's data residency policy against the
// edge-resolved region. Returns true if the check passed or was skipped,
// false if the request was refused.
func (h *Handler) checkResidency(ctx context.Context, w http.ResponseWriter, r *http.Request, rc *reqCtx, claims *envelopeClaims, resolved *tenantctx.Context) bool {
	resolvedRegion := r.Header.Get("X-Zoiko-Resolved-Region")
	if resolvedRegion == "" {
		// No region header means this route hasn't been onboarded onto
		// GTRM-resolved routing yet — no comparison is made.
		return true
	}

	policyID := resolved.ResidencyPolicyID
	if policyID == "" {
		// No policy means nothing to enforce.
		return true
	}

	residency, err := h.tenant.Residency(ctx, claims.TenantID, policyID)
	switch {
	case err == nil:
		// Policy found; check mode and region.
		if residency.Mode == "STRICT_REGION" && residency.RegionCode != "" && residency.RegionCode != resolvedRegion {
			h.log.Warn("residency policy mismatch — refusing write",
				zap.String("principal_id", claims.Principal.PrincipalID),
				zap.String("tenant_id", claims.TenantID),
				zap.String("policy_id", policyID),
				zap.String("policy_mode", residency.Mode),
				zap.String("policy_region", residency.RegionCode),
				zap.String("edge_region", resolvedRegion),
			)
			h.metrics.TenantContext("residency_denied")
			h.siem.Stream(ctx, claims.TenantID, "residency_denied", siem.SeverityHigh,
				"residency policy "+policyID+" requires region "+residency.RegionCode+", edge resolved "+resolvedRegion)
			h.refuse(w, r, rc, refusal{
				outcome: outcomeResidencyDenied, code: "context_invalid", status: http.StatusForbidden,
				detail: "data residency policy requires region " + residency.RegionCode,
				severity: siem.SeverityHigh, dedicated: true,
				headers: [][2]string{{"X-Residency-Policy-Id", policyID}, {"X-Residency-Required-Region", residency.RegionCode}},
			})
			return false
		}
		return true
	case errors.Is(err, tenantctx.ErrResidencyUnknown):
		// Unknown policy on a write fails closed.
		h.log.Warn("residency policy unknown — failing write closed",
			zap.String("principal_id", claims.Principal.PrincipalID),
			zap.String("tenant_id", claims.TenantID),
			zap.String("policy_id", policyID),
		)
		h.metrics.TenantContext("residency_unknown")
		h.siem.Stream(ctx, claims.TenantID, "residency_denied", siem.SeverityHigh,
			"residency policy "+policyID+" not resolvable")
		h.refuse(w, r, rc, refusal{
			outcome: outcomeResidencyDenied, code: "context_invalid", status: http.StatusForbidden,
			detail: "residency policy not resolvable",
			severity: siem.SeverityHigh, dedicated: true,
			headers: [][2]string{{"X-Residency-Policy-Id", policyID}},
		})
		return false
	default:
		// Registry unreachable: fail closed on a write.
		h.log.Error("residency policy lookup unavailable — failing write closed",
			zap.String("principal_id", claims.Principal.PrincipalID),
			zap.String("tenant_id", claims.TenantID),
			zap.String("policy_id", policyID),
			zap.Error(err),
		)
		h.metrics.TenantContext("residency_unresolved")
		h.refuse(w, r, rc, refusal{
			outcome: outcomeResidencyUnresolved, code: "context_invalid", status: http.StatusServiceUnavailable,
			detail: "residency policy could not be resolved",
			retryable: true, retryAfter: 5,
			headers: [][2]string{{"X-Residency-Policy-Id", policyID}, {"X-Tenant-Context", "unresolved"}},
		})
		return false
	}
}

// clientIP returns the client address for rate limiting and risk scoring.
// It uses the trusted proxy configuration: the right-most X-Forwarded-For
// entry NOT in a trusted CIDR is the client IP. An untrusted peer's XFF
// is ignored. TrustedProxyDepth limits how many trusted hops to skip from
// the right; 0 means only the immediate peer is trusted.
func (h *Handler) clientIP(r *http.Request) string {
	if len(h.cfg.TrustedProxyCIDRs) == 0 {
		// No trusted proxy config: fall back to rightmost hop (original behavior)
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			if hop := strings.TrimSpace(hops[i]); hop != "" {
				return hop
			}
		}
		return r.RemoteAddr
	}

	// Parse X-Forwarded-For hops
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	if len(hops) == 0 {
		return r.RemoteAddr
	}

	// TrustedProxyDepth limits how many hops from the right we trust.
	// We skip trusted hops from the right and return the first untrusted one.
	depth := h.cfg.TrustedProxyDepth
	if depth <= 0 {
		depth = 1
	}

	// Build a list of hops from right to left (closest proxy first)
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if hop == "" {
			continue
		}

		// Check if this hop is in a trusted CIDR
		trusted := false
		for _, cidr := range h.cfg.TrustedProxyCIDRs {
			_, network, err := net.ParseCIDR(cidr)
			if err != nil {
				continue
			}
			if network.Contains(net.ParseIP(hop)) {
				trusted = true
				break
			}
		}

		if trusted {
			depth--
			if depth <= 0 {
				continue
			}
		} else {
			// This is the first untrusted hop - the real client
			return hop
		}
	}

	// All hops were trusted or we ran out of depth - fall back to rightmost
	if len(hops) > 0 {
		for i := len(hops) - 1; i >= 0; i-- {
			if hop := strings.TrimSpace(hops[i]); hop != "" {
				return hop
			}
		}
	}
	return r.RemoteAddr
}

// bearerToken extracts the credential from an Authorization header.
//
// The scheme is matched case-insensitively: RFC 7235 §2.1 defines auth-scheme
// as a case-insensitive token, and RFC 6750 inherits that. A strict
// HasPrefix("Bearer ") refused "bearer <token>" — a spelling several HTTP
// clients emit by default — with the same 401 as a forged credential, which is
// the least diagnosable way to fail a conformant caller.
func bearerToken(header string) (string, bool) {
	const prefix = "bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	tok := strings.TrimSpace(header[len(prefix):])
	if tok == "" {
		return "", false
	}
	return tok, true
}

// Outcome labels, mirroring internal/telemetry's exported constants.
//
// Duplicated rather than imported because the handler deliberately does not
// depend on internal/telemetry — see DomainMetrics. The audit script compares
// the two lists so they cannot drift apart unnoticed.
const (
	outcomeAllowed                  = "allowed"
	outcomeNoToken                  = "no_token"
	outcomeInvalidToken             = "invalid_token"
	outcomeIncompleteClaims         = "incomplete_claims"
	outcomeTenantHostnameMismatch   = "tenant_hostname_mismatch"
	outcomeCartaBlocked             = "carta_blocked"
	outcomeTenantContextDenied      = "tenant_context_denied"
	outcomeTenantContextUnresolved  = "tenant_context_unresolved"
	outcomeSessionRevoked           = "session_revoked"
	outcomeSessionStatusUnavailable = "session_status_unavailable"
	outcomeStepUpRequired           = "step_up_required"
	outcomeCartaUnavailable         = "carta_unavailable"
	outcomeRateLimited              = "rate_limited"
	outcomeOverloaded               = "overloaded"
	outcomeResidencyDenied          = "residency_denied"
	outcomeResidencyUnresolved      = "residency_unresolved"
	// outcomeTokenExchangeUnavailable: a route that needs its own audience
	// (GW-5) could not get one. Was "overloaded", which it is not.
	outcomeTokenExchangeUnavailable = "token_exchange_unavailable"
)

// denialReasonHeader names why a request was refused, on every refusal.
//
// Traefik returns an unsuccessful ForwardAuth reply to the client verbatim —
// status, body and headers — so this reaches the caller and is what lets a
// console tell the gateway's own refusals apart from the backend's.
const denialReasonHeader = "X-Auth-Denial-Reason"

// sessionLive runs the AU-01 revocation check and writes the refusal: 401
// session_revoked for an ended session, 503 when identity-context-svc cannot
// answer and the check fails closed.
func (h *Handler) sessionLive(ctx context.Context, w http.ResponseWriter, r *http.Request, rc *reqCtx, token string, claims *envelopeClaims) bool {
	if h.revocation == nil {
		return true
	}
	c := &idenv.Claims{TenantID: claims.TenantID, SID: claims.SID}
	c.Principal.PrincipalID = claims.Principal.PrincipalID
	c.SessionTrustPosture.SessionContextID = claims.SessionTrustPosture.SessionContextID
	err := h.revocation.Check(ctx, token, c)
	switch {
	case err == nil:
		return true
	case errors.Is(err, idenv.ErrRevoked):
		h.log.Info("gateway refused a revoked session", zap.String("principal_id", claims.Principal.PrincipalID),
			zap.String("session_context_id", c.SessionContextID()), zap.Error(err))
		h.refuseAuth(w, r, rc, outcomeSessionRevoked, "session revoked")
	default:
		h.log.Error("identity session status unavailable — failing closed", zap.Error(err))
		h.refuse(w, r, rc, refusal{
			outcome: outcomeSessionStatusUnavailable, code: "auth_denied", status: http.StatusServiceUnavailable,
			detail: "session status unavailable", retryable: true, retryAfter: 5,
		})
	}
	return false
}

// setAuthnAge stamps X-Authn-Age-Seconds from authTime (Unix seconds), or
// leaves it unset when the age cannot be stated honestly.
func setAuthnAge(w http.ResponseWriter, authTime int64, now time.Time) {
	if authTime <= 0 {
		return
	}
	age := now.Unix() - authTime
	if age < -int64(maxAuthTimeSkew/time.Second) {
		return
	}
	if age < 0 {
		age = 0
	}
	w.Header().Set("X-Authn-Age-Seconds", strconv.FormatInt(age, 10))
}

// lookupAudience finds the target audience for the given forwarded URI.
// It matches the longest path prefix in GatewayAudienceRoutes.
func (h *Handler) lookupAudience(forwardedURI string) string {
	if h.cfg.GatewayAudienceRoutes == nil {
		return ""
	}
	// Match the longest prefix.
	var bestMatch string
	var bestAudience string
	for prefix, audience := range h.cfg.GatewayAudienceRoutes {
		if strings.HasPrefix(forwardedURI, prefix) {
			if len(prefix) > len(bestMatch) {
				bestMatch = prefix
				bestAudience = audience
			}
		}
	}
	return bestAudience
}
