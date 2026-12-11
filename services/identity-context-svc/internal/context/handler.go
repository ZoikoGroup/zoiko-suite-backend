package context

import (
	// stdlib context, imported inside package context: the import name
	// shadows this package's own name within the file, which is never used to
	// qualify its own identifiers. Same pattern as interfaces.go.
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/domain"
	svcenvelope "zoiko.io/identity-context-svc/internal/envelope"
	"zoiko.io/identity-context-svc/internal/lifecycle"
	"zoiko.io/identity-context-svc/internal/metrics"
	"zoiko.io/identity-context-svc/internal/ratelimit"
	"zoiko.io/identity-context-svc/internal/session"
	"zoiko.io/identity-context-svc/internal/store"
	idenv "zoiko.io/identity-envelope"
	"zoiko.io/identity-envelope/apicontract"
)

// Action constants passed to authorization-svc as action_type.
//
// Every authorize call carries the caller's verified tenant AND the legal
// entity the verified envelope names. authorization-svc resolves an entity's
// owning tenant from the entity registry and refuses a question whose entity
// and tenant disagree (tenant_scope_mismatch), so the entity position must
// hold the real legal entity — never the tenant id standing in for it.
const (
	IdentitySessionRead       = "IDENTITY_SESSION_READ"
	IdentitySessionInvalidate = "IDENTITY_SESSION_INVALIDATE"
	IdentityPrincipalRead     = "IDENTITY_PRINCIPAL_READ"
	IdentityAuthEventsRead    = "IDENTITY_AUTH_EVENTS_READ"
	IdentitySubjectMerge      = "IDENTITY_SUBJECT_MERGE"
	IdentityPrincipalStatus   = "IDENTITY_PRINCIPAL_STATUS_SET"
	// Subject lifecycle (IC-1).
	IdentityPrincipalCreate      = "IDENTITY_PRINCIPAL_CREATE"
	IdentityPasswordResetRequest = "IDENTITY_PASSWORD_RESET_REQUEST"
	IdentityPasswordResetApprove = "IDENTITY_PASSWORD_RESET_APPROVE"
)

// AuthzChecker is the authorization-svc contract this handler depends on.
type AuthzChecker interface {
	// legalEntityID is the legal entity from the caller's verified envelope
	// (X-Legal-Entity-Id). It must be a legal entity, NOT the tenant: the
	// authorization service resolves the entity's owning tenant from the
	// registry and answers 403 tenant_scope_mismatch when the value is a
	// tenant id. tenantID is the caller's gateway-verified tenant scope,
	// forwarded to authorization-svc as X-Tenant-Id. Without the tenant
	// /v1/authorize answers 400 envelope_incomplete and this client fails
	// closed, so every guarded route below reports an outage instead of a
	// decision.
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType, tenantID string) error
}

// Handler exposes the inbound REST endpoints defined in openapi.yaml.
type Handler struct {
	resolver   *Resolver
	auth       *Authenticator
	sessions   SessionCache
	principals PrincipalStore
	authz      AuthzChecker
	log        *zap.Logger

	// environment is stamped on every TenantContextDecision. Held on the
	// handler rather than read from config at each call because it is a
	// deployment fact, not a request one.
	environment domain.Environment

	// support backs the AttachSupportContext command family. Nil when support
	// context is not wired, in which case those routes answer 501 rather than
	// panicking — an unconfigured privileged command should be unavailable,
	// not silently permissive.
	support *SupportService

	// cache backs RefreshTenantContextCache and InvalidateTenantContext.
	cache *ContextCacheService

	// mfa backs the second-factor routes. Nil answers 501, like support.
	mfa *MFAService

	// ── Auth plane closure (AU-04, AU-06, AU-01) ─────────────────────────────
	limiter      *ratelimit.Limiter
	trusted      []*net.IPNet
	authEndpoint string
	peerName     func(*http.Request) string
	endLogin     func(ctx context.Context, tenantID, sid, reason, actor, correlationID string) error
	dpop         *idenv.DPoPVerifier

	// status backs PUT /v1/principals/{id}/status. Nil answers 501.
	status StatusChanger

	// lifecycle backs the subject lifecycle commands (CreateSubject, Invite,
	// Activate, ChangePassword, ForgotPassword, RequestReset, DecideReset,
	// CompleteReset). Nil answers 501 for those routes.
	lifecycle *lifecycle.Service

	// console backs the IC-2 read models; cursors signs their next_cursor.
	// Nil answers 501 for those routes.
	console ConsoleReader
	cursors *apicontract.CursorSigner

	// identity backs the ORG-01 reads under /v1/identities. Nil answers 501.
	identity IdentityReader

	// merger backs POST /v1/identities/{id}/merge. Nil answers 501.
	merger IdentityMerger

	// metrics holds the IC-8 instruments; nil disables IAM-8 revocation lag recording.
	metrics *metrics.IC8

	// devLinks reads the development link store (local/development only,
	// DEV_CREDENTIAL_LINKS_READABLE). Nil: the route is not mounted at all.
	devLinks DevLinkReader
}

// DevLinkReader returns the last activation or reset link the development
// link store holds for a principal (lifecycle.DevNotifier). purpose is
// domain.CredentialTokenActivation or domain.CredentialTokenReset.
type DevLinkReader func(tenantID, principalID, purpose string) (link string, expiresAt time.Time, ok bool)

// WithDevCredentialLinks mounts GET /v1/dev/credential-links/{principalID}.
// cmd/server passes it only when the development store is in use and
// DEV_CREDENTIAL_LINKS_READABLE is set, which config refuses outside
// local/development.
func (h *Handler) WithDevCredentialLinks(read DevLinkReader) *Handler {
	h.devLinks = read
	return h
}

// StatusChanger changes a principal's status as one governed command: the
// status row, its decision-log entry and its events in one transaction, then
// every session the principal holds ended on a disable or suspension
// (internal/lifecycle.Service.SetStatus).
//
// The route used to call PrincipalStore.UpdateStatus, which wrote the row and
// a decision-log entry and nothing else: no event ever told another service,
// so authorization-svc kept a disabled principal ACTIVE, and the principal's
// live sessions ran to expiry (Group 1 re-audit F-3, 19 Oct 2026).
type StatusChanger interface {
	ChangeStatus(ctx context.Context, tenantID, actorID, principalID string,
		status domain.PrincipalStatus, reason, correlationID string) error
}

// WithStatusChanger wires the principal-status command.
func (h *Handler) WithStatusChanger(s StatusChanger) *Handler {
	h.status = s
	return h
}

// WithLifecycle wires the subject lifecycle commands.
func (h *Handler) WithLifecycle(s *lifecycle.Service) *Handler {
	h.lifecycle = s
	return h
}

// WithMetrics wires the IC-8 instruments for IAM-8 revocation SLO measurement.
func (h *Handler) WithMetrics(m *metrics.IC8) *Handler {
	h.metrics = m
	return h
}

// WithDPoP verifies DPoP proofs at resolve, so a DPoP-bound access token
// resolves only for the holder of its key (AU-27).
func (h *Handler) WithDPoP(d *idenv.DPoPVerifier) *Handler {
	h.dpop = d
	return h
}

// WithLoginThrottle installs source-level throttling on the credential
// routes (AU-04). trusted are the proxies whose X-Forwarded-For is believed.
func (h *Handler) WithLoginThrottle(l *ratelimit.Limiter, trusted []*net.IPNet) *Handler {
	h.limiter, h.trusted = l, trusted
	return h
}

// WithAuthenticateEndpoint sets the /v1/authenticate mode: "internal" (mTLS
// peers only), "open" (local), "disabled" (AU-06; IAM §18 prohibits the
// password grant for clients — they use the authorization code flow).
func (h *Handler) WithAuthenticateEndpoint(mode string, peerName func(*http.Request) string) *Handler {
	h.authEndpoint, h.peerName = mode, peerName
	return h
}

// WithLoginSessionEnder lets an invalidation (LOGOUT, ADMIN_REVOKE,
// RISK_ESCALATION) end the login session too, so a refresh token cannot mint a
// replacement envelope (AU-01).
func (h *Handler) WithLoginSessionEnder(f func(ctx context.Context, tenantID, sid, reason, actor, correlationID string) error) *Handler {
	h.endLogin = f
	return h
}

// throttle applies the source limits; false means a 429 was written.
func (h *Handler) throttle(w http.ResponseWriter, r *http.Request, endpoint, tenantID string) (string, bool) {
	ip := ratelimit.ClientIP(r, h.trusted)
	if h.limiter == nil {
		return ip, true
	}
	if d := h.limiter.Attempt(r.Context(), endpoint, ip, tenantID); !d.Allowed {
		h.log.Warn("credential endpoint throttled", zap.String("endpoint", endpoint), zap.String("reason", d.Reason),
			zap.String("client_ip_hash", ratelimit.HashIP(ip)))
		w.Header().Set("Retry-After", d.RetryAfterSeconds())
		writeCoded(w, r, http.StatusTooManyRequests, "too_many_attempts", "too many attempts; retry later")
		return ip, false
	}
	return ip, true
}

// WithMFA wires the TOTP second factor and step-up routes.
func (h *Handler) WithMFA(m *MFAService) *Handler {
	h.mfa = m
	return h
}

func NewHandler(
	resolver *Resolver,
	auth *Authenticator,
	sessions SessionCache,
	principals PrincipalStore,
	authz AuthzChecker,
	log *zap.Logger,
) *Handler {
	return &Handler{
		resolver:    resolver,
		auth:        auth,
		sessions:    sessions,
		principals:  principals,
		authz:       authz,
		log:         log,
		environment: domain.EnvironmentLocal,
	}
}

// WithEnvironment sets the deployment tier recorded on every decision.
func (h *Handler) WithEnvironment(e domain.Environment) *Handler {
	if e.Valid() {
		h.environment = e
	}
	return h
}

// WithSupport wires the privileged support-context commands.
func (h *Handler) WithSupport(s *SupportService) *Handler {
	h.support = s
	return h
}

// WithContextCache wires RefreshTenantContextCache and InvalidateTenantContext.
func (h *Handler) WithContextCache(c *ContextCacheService) *Handler {
	h.cache = c
	return h
}

// ── What is guarded here, and the one route that cannot be ──────────────
//
// POST /v1/context/resolve has NO principal or authorization guard, and a
// guard there would be circular. It takes a token in the request body and
// returns a signed IdentityContextEnvelope JWT, answering 401 on
// ErrTokenInvalid / ErrNoToken. It IS the authentication endpoint — the
// thing that mints the envelope every other service trusts. Requiring a
// verified principal before it would mean needing an envelope in order to
// obtain one.
//
// That is the strongest instance of the row 84d pattern in the estate,
// stronger than carta's /evaluate (which scores a principal) or
// siem's /stream (which records an authentication failure). All three want
// SERVICE identity via mTLS, not a user principal.
// TestResolveStillWorksWithoutIdentityHeaders pins it.
//
// Everything else is guarded, and two of them were CROSS-TENANT before this
// change — not merely unauthorized:
//
//   - GET /context/session/{id} had no tenant check at all and returns
//     EnvelopeJWT, the signed envelope itself. Knowing a session id was
//     enough to obtain a working credential for that identity, in any
//     tenant. That is credential theft, not a data leak, and it is the most
//     severe defect found in Priority 2b.
//   - POST /context/session/{id}/invalidate had no tenant check either, so
//     any caller could force-logout any principal in any tenant — and the
//     actor recorded against it came from an unverified
//     X-Actor-Principal-ID header, so the audit trail named whoever the
//     caller claimed to be.
//
// The four principal routes were already tenant-scoped (they pass tenantID
// to the store); they lacked authorization only.

// requireTenant returns the gateway-verified tenant, or refuses.
//
// Kept as 401 rather than the pre-existing 400: a request with no verified
// tenant is unauthenticated, not malformed. The three principal read routes
// previously answered 400 here, which is a smaller thing but wrong in a way
// that matters for a client deciding whether to retry or re-authenticate.
func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenantID := r.Header.Get("X-Tenant-Id")
	if tenantID == "" {
		writeError(w, r, http.StatusUnauthorized,
			"X-Tenant-Id is required — the gateway sets it from a verified identity envelope")
		return "", false
	}
	return tenantID, true
}

// requirePrincipal returns the gateway-verified calling principal.
//
// X-Actor-Principal-ID is deliberately NOT accepted as a source here. It was
// read directly by InvalidateSession and UpdatePrincipalStatus and recorded
// as the actor without ever being verified, which made the audit trail
// self-reported: a caller chose the name that would appear against a forced
// logout or a status change. The gateway-verified X-Principal-Id is the only
// identity this handler will attribute an action to.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, r, http.StatusUnauthorized,
			"X-Principal-Id is required — the gateway sets it from a verified identity envelope")
		return "", false
	}
	return principalID, true
}

// requireCorrelation returns the request's correlation id, or refuses.
//
// §4's Engineering Interaction Wireframe marks every GOV-01 QUERY "Read-only;
// scoped; correlation required". Scoped was enforced by requireTenant and
// requirePrincipal; correlation was not enforced by anything. The envelope
// middleware parses and REPORTS it, but its default mode is write-strict,
// which refuses material writes and admits reads — so a bare GET carrying no
// correlation succeeded and produced a decision nothing could later be traced
// to.
//
// 400 rather than 401: the caller is authenticated and scoped, the request is
// simply not traceable, which is a malformed request rather than an
// unauthenticated one.
func (h *Handler) requireCorrelation(w http.ResponseWriter, r *http.Request) (string, bool) {
	correlationID := strings.TrimSpace(r.Header.Get("X-Correlation-ID"))
	if correlationID == "" {
		writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeContextUnresolved,
			"X-Correlation-ID is required on GOV-01 queries — a governance read must be traceable to the story that caused it")
		return "", false
	}
	return correlationID, true
}

// authorizeUnlessSelf permits an action on the caller's OWN principal or
// session without an authorization round-trip, and requires a grant
// otherwise.
//
// The exemption is load-bearing, not a convenience. Reading your own roles,
// your own delegations, or your own session is ordinary platform traffic; if
// it needed an explicit grant, every principal on the platform would need
// one and the check would be noise that everybody holds. What is privileged
// is reading or acting on SOMEONE ELSE'S — which is exactly the case that
// previously had no check at all.
//
// Note this is not applied to status changes: see UpdatePrincipalStatus.
func (h *Handler) authorizeUnlessSelf(w http.ResponseWriter, r *http.Request, callerPrincipalID, subjectPrincipalID, tenantID, action string) bool {
	if callerPrincipalID == subjectPrincipalID {
		return true
	}
	return h.authorizeFor(w, r, callerPrincipalID, tenantID, action, subjectPrincipalID)
}

// SupportAwareAuthz is an authorization client that can name a support grant
// and the person whose data an action reads (authorization-svc /v1/authorize
// support_context_id and data_subject_id, 11 Dec 2026).
type SupportAwareAuthz interface {
	CheckAllowedUnderSupport(ctx context.Context, principalID, legalEntityID, actionType, tenantID, supportContextID, dataSubjectID string) error
}

// authorizeFor is authorize for an action on subjectPrincipalID's records.
// When the caller's verified envelope carries a support grant that covers the
// subject, the question names the grant and the subject, so authorization-svc
// can answer it under the grant's read-only support session. Otherwise it is
// the caller's standing access, exactly as authorize.
func (h *Handler) authorizeFor(w http.ResponseWriter, r *http.Request, callerPrincipalID, tenantID, action, subjectPrincipalID string) bool {
	return h.authorizeUnderGrant(w, r, callerPrincipalID, tenantID, action, func(*domain.SupportContext) string { return subjectPrincipalID })
}

// authorizeForGrantSubject is authorizeFor for a command with no subject of
// its own (a cache refresh): under a grant, the grant's subject.
func (h *Handler) authorizeForGrantSubject(w http.ResponseWriter, r *http.Request, callerPrincipalID, tenantID, action string) bool {
	return h.authorizeUnderGrant(w, r, callerPrincipalID, tenantID, action, func(sc *domain.SupportContext) string {
		if sc.SubjectPrincipalID == nil {
			return ""
		}
		return *sc.SubjectPrincipalID
	})
}

func (h *Handler) authorizeUnderGrant(w http.ResponseWriter, r *http.Request, callerPrincipalID, tenantID, action string,
	subjectOf func(*domain.SupportContext) string) bool {
	sc, ok := h.supportGrantOf(w, r, callerPrincipalID, tenantID)
	if !ok {
		return false
	}
	if sc == nil {
		return h.authorize(w, r, callerPrincipalID, tenantID, action)
	}
	subject := subjectOf(sc)
	if !sc.Covers(subject) || (sc.SubjectPrincipalID != nil && subject == "") {
		// Not the grant's subject: the caller's own standing access.
		return h.authorize(w, r, callerPrincipalID, tenantID, action)
	}
	sa, ok := h.authz.(SupportAwareAuthz)
	if !ok {
		// A grant this client cannot name is refused, never read as no grant.
		writeError(w, r, http.StatusServiceUnavailable, "authorization service unavailable")
		return false
	}
	err := sa.CheckAllowedUnderSupport(r.Context(), callerPrincipalID, legalEntityOf(r), action, tenantID, sc.SupportContextID, subject)
	if err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, r, http.StatusForbidden, "not authorized to perform this action")
			return false
		}
		h.log.Error("authorization check under a support grant failed", zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "authorization service unavailable")
		return false
	}
	return true
}

// supportGrantOf returns the live support grant the request's verified
// envelope carries, nil when it carries none. ok is false when a response was
// written. The grant is re-checked here on every request, so a revoked or
// expired grant is refused at once rather than when authorization-svc
// consumes the revocation.
func (h *Handler) supportGrantOf(w http.ResponseWriter, r *http.Request, callerPrincipalID, tenantID string) (*domain.SupportContext, bool) {
	if h.mfa == nil || h.support == nil {
		return nil, true
	}
	bearer, has := bearerToken(r.Header.Get("Authorization"))
	if !has {
		return nil, true
	}
	env, err := h.mfa.envelopes.Verify(bearer)
	if err != nil || env.SupportContextID == nil || *env.SupportContextID == "" {
		return nil, true
	}
	c, ok := h.mfaCaller(w, r)
	if !ok {
		return nil, false
	}
	if c.Principal.PrincipalID != callerPrincipalID || c.Principal.TenantID != tenantID {
		writeCoded(w, r, http.StatusForbidden, errCodeIdentityMismatch, "the session does not match the caller")
		return nil, false
	}
	sc, err := h.support.Verify(r.Context(), *env.SupportContextID, tenantID, callerPrincipalID, "")
	switch {
	case errors.Is(err, domain.ErrSupportContextExpired), errors.Is(err, domain.ErrSupportContextNotFound):
		writeCoded(w, r, http.StatusForbidden, "support_context_ended",
			"your support access has ended; return to your own view")
		return nil, false
	case err != nil:
		h.log.Error("support grant check failed", zap.Error(err))
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable, "could not check the support grant")
		return nil, false
	}
	return sc, true
}

// authorize asks authorization-svc whether this principal may perform
// action within tenantID at the legal entity the verified envelope carries,
// and fails CLOSED.
//
// The legal entity is load-bearing, not decoration. authorization-svc
// resolves which tenant owns the entity, and refuses a question whose entity
// and tenant disagree. This call passed the TENANT id in the entity position
// (a merge artifact carried over from a 3-argument client whose slot meant
// "scope"), so every guarded command answered 503 Service Unavailable once
// the authorization service began enforcing entity scope: it replied 403
// tenant_scope_mismatch and this client failed closed. The grant seeded for
// the old convention (an assignment keyed at legal_entity_id = tenant id)
// could never be reached; grants are matched at the real entity.
func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, principalID, tenantID, action string) bool {
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityOf(r), action, tenantID); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, r, http.StatusForbidden, "not authorized to perform this action")
			return false
		}
		h.log.Error("authorization check failed", zap.Error(err))
		writeError(w, r, http.StatusServiceUnavailable, "authorization service unavailable")
		return false
	}
	return true
}

// legalEntityOf returns the legal entity the request is acting within, from
// the envelope middleware's parsed envelope when present (the production
// path) and from the raw header otherwise (handler unit tests drive handlers
// without the middleware mounted).
func legalEntityOf(r *http.Request) string {
	if e, ok := svcenvelope.FromContext(r.Context()); ok {
		return e.LegalEntityID
	}
	return strings.TrimSpace(r.Header.Get(svcenvelope.HeaderLegalEntityID))
}

// RegisterRoutes mounts all endpoints under a chi Router.
// All routes are under /v1/ per URI versioning strategy.
func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1", func(r chi.Router) {
		r.Post("/authenticate", h.Authenticate)

		// ── Second factor (TOTP) and step-up ─────────────────────────────────
		// Each identifies its caller by the session envelope in Authorization,
		// never by X-Principal-Id. See handler_mfa.go.
		r.Post("/authenticate/step-up", h.StepUp)
		r.Post("/mfa/totp/enroll", h.EnrollTOTP)
		r.Post("/mfa/totp/activate", h.ActivateTOTP)
		r.Post("/mfa/totp/revoke", h.RevokeTOTP)
		r.Get("/mfa/factors", h.ListMFAFactors)
		r.Post("/principals/{principalID}/mfa/reset", h.ResetPrincipalMFA)
		r.Post("/principals/{principalID}/password/unlock", h.UnlockPrincipalPassword)

		// ── Passkeys (WebAuthn, AU-11) ───────────────────────────────────────
		// Same caller rule as TOTP. See handler_passkeys.go.
		r.Post("/mfa/passkeys/register/begin", h.BeginPasskeyRegistration)
		r.Post("/mfa/passkeys/register/finish", h.FinishPasskeyRegistration)
		r.Get("/mfa/passkeys", h.ListPasskeys)
		r.Post("/mfa/passkeys/revoke", h.RevokePasskey)
		r.Post("/authenticate/step-up/passkey/begin", h.BeginPasskeyStepUp)
		r.Post("/authenticate/step-up/passkey/finish", h.FinishPasskeyStepUp)

		// ── GOV-01 queries ───────────────────────────────────────────────────
		// ResolveTenantContext
		r.Post("/context/resolve", h.ResolveContext)
		// GetEffectiveContext
		r.Get("/context/session/{sessionContextID}", h.GetSession)
		// ExplainContextResolution
		r.Get("/context/session/{sessionContextID}/explain", h.ExplainContext)

		// ── GOV-01 commands ──────────────────────────────────────────────────
		r.Post("/context/session/{sessionContextID}/invalidate", h.InvalidateSession)
		// RefreshTenantContextCache
		r.Post("/context/cache/refresh", h.RefreshContextCache)
		// InvalidateTenantContext — tenant-wide, distinct action from the
		// per-session invalidate above. See InvalidateTenantContext.
		r.Post("/context/tenant/invalidate", h.InvalidateTenantContext)

		// AttachSupportContext (privileged)
		r.Post("/context/support", h.AttachSupportContext)
		// Self-service support (11 Dec 2026): the caller is the envelope's
		// principal. See handler_support_self.go.
		r.Post("/me/support-requests", h.RequestSupportForMe)
		r.Get("/me/support-requests", h.ListMySupport)
		r.Post("/me/support-requests/{supportContextID}/end", h.EndMySupport)
		r.Get("/me/support-agents", h.ListSupportAgents)
		r.Get("/context/support/{supportContextID}", h.GetSupportContext)
		r.Delete("/context/support/{supportContextID}", h.RevokeSupportContext)
		// The review half of §1's "followed by reconciliation/review". The
		// reconciler goroutine reports what is pending; this closes one.
		r.Post("/context/support/{supportContextID}/review", h.ReviewSupportContext)
		// The approver's own call: an attach is only a request (S1-1).
		r.Post("/context/support/{supportContextID}/approve", h.ApproveSupportContext)

		r.Get("/principals/{principalID}", h.GetPrincipal)
		r.Get("/principals/{principalID}/roles", h.GetPrincipalRoles)
		r.Get("/principals/{principalID}/delegations", h.GetPrincipalDelegations)
		r.Put("/principals/{principalID}/status", h.UpdatePrincipalStatus)

		// ── Console read models (IC-2) ─────────────────────────────────────────
		r.Get("/principals", h.ListPrincipals)
		r.Get("/principals/{principalID}/assurance-history", h.GetAssuranceHistory)
		r.Get("/context/sessions", h.ListSessions)
		r.Get("/context/support", h.ListSupportContexts)
		r.Get("/authentication-events", h.ListAuthenticationEvents)
		r.Get("/identity/summary", h.GetIdentitySummary)

		// ── Subject identity and merge (IC-3) ──────────────────────────────────
		r.Get("/subjects/{principalID}", h.GetSubjectIdentity)
		r.Get("/subjects/{principalID}/links", h.ListIdentityLinks)
		r.Post("/subjects/{survivorID}/merge", h.MergeDuplicateIdentity)

		// ── Subject lifecycle (IC-1) ─────────────────────────────────────────
		// CreateSubject / Invite: an administrator creates a subject.
		r.Post("/principals", h.CreateSubject)
		r.Post("/principals/{principalID}/invite", h.InviteSubject)
		// Pre-session credential flows (no verified caller): activation,
		// self-service change, forgotten-password, complete-reset.
		r.Post("/account/activate", h.ActivateAccount)
		r.Post("/account/password", h.ChangePassword)
		r.Post("/account/password/forgot", h.ForgotPassword)
		r.Post("/account/password/reset", h.CompleteReset)
		// Administrator-initiated reset, awaiting independent approval.
		r.Post("/principals/{principalID}/password-resets", h.RequestReset)
		r.Post("/password-resets/{resetID}/decide", h.DecideReset)
		r.Get("/password-resets/{resetID}", h.GetReset)
		// The Password resets register (console read model).
		r.Get("/password-resets", h.ListPasswordResets)
		// Local/development only: the link a local stack would have emailed.
		if h.devLinks != nil {
			r.Get("/dev/credential-links/{principalID}", h.GetDevCredentialLink)
		}

		// ── ORG-01 identity surface (handler_identity.go) ────────────────────
		// The same spec operations as /subjects above, over the
		// assurance-observation and filtered authentication-event read models.
		// Both merge routes share one alias ledger check (store.mergedAway).
		r.Get("/identities/{principalID}", h.GetIdentity)
		r.Get("/identities/{principalID}/links", h.ListIdentityProviderLinks)
		r.Get("/identities/{principalID}/assurance-history", h.GetIdentityAssuranceHistory)
r.Get("/identities/{principalID}/authentication-events", h.ListIdentityAuthenticationEvents)
		r.Post("/identities/{principalID}/merge", h.MergeIdentity)

		// ── Internal: revocation SLO (IAM-8) ───────────────────────────────────────
		// Called by gateway-auth-svc /verify when it confirms a session is revoked.
		r.Post("/internal/revocation/verify", h.VerifyRevocation)
	})
}

// ── POST /v1/context/resolve ─────────────────────────────────────────────────

func (h *Handler) ResolveContext(w http.ResponseWriter, r *http.Request) {
	var req domain.ResolveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeContextUnresolved, "invalid request body")
		return
	}

	// Server-resolved, never client-supplied. The fields carry json:"-" so a
	// body that names them is ignored, and they are filled here from what the
	// SERVER observed about the connection.
	req.IngressSource = CanonicalIngress(r)
	req.Environment = h.environment
	// A support-scoped resolve carries its grant so every session issued under
	// an elevation is attributable to it. Absent for ordinary traffic.
	//
	// This header is CLIENT-SUPPLIED and is not sanitized at the edge — the
	// gateway's authResponseHeaders list does not include it and neither does
	// the GTRM edge strip. Taking it here is therefore an assertion, not a
	// fact; the resolver verifies it against the grant register before any
	// session is attributed to it. See Resolver.verifySupportContext.
	if scID := r.Header.Get("X-Support-Context-Id"); scID != "" {
		req.SupportContextID = &scID
	}

	// Canonical envelope facts the middleware already parsed and validated.
	// Read from the resolved envelope rather than re-read from headers, so
	// there is exactly one place in the service that decides what these mean.
	if env, ok := svcenvelope.FromContext(r.Context()); ok {
		req.SourceChannel = string(env.SourceChannel)
		req.WorkloadID = env.WorkloadID
		req.CausationID = env.CausationID
	}
	if proof := r.Header.Get(idenv.HeaderDPoP); proof != "" && h.dpop != nil {
		pf, err := h.dpop.Verify(proof, idenv.RequestMethod(r), idenv.RequestHTU(r), req.BearerToken)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `DPoP error="invalid_dpop_proof"`)
			writeCoded(w, r, http.StatusUnauthorized, "invalid_dpop_proof", err.Error())
			return
		}
		req.DPoPJKT = pf.JKT
	}

	// ResolveTenantContext is a GOV-01 query: "correlation required" (S1-3 /
	// R-1). The body's correlation_id wins; the header is taken when the body
	// has none, so a header-only caller no longer stores a session with an
	// empty correlation, and a request with neither is refused.
	if strings.TrimSpace(req.CorrelationID) == "" {
		correlationID, ok := h.requireCorrelation(w, r)
		if !ok {
			return
		}
		req.CorrelationID = correlationID
	}

	result, err := h.resolver.Resolve(r.Context(), req)
	if err != nil {
		h.log.Warn("resolve failed",
			zap.Error(err),
			zap.String("ingress", req.IngressSource),
			zap.String("correlation_id", req.CorrelationID))
		switch {
		case errors.Is(err, domain.ErrIngressTenantMismatch):
			// 401, not 403. The caller is not forbidden from an action — the
			// context in which they claimed to act could not be established.
			writeCoded(w, r, http.StatusUnauthorized, domain.ErrCodeContextUnresolved,
				"context could not be resolved for this request")
		case errors.Is(err, domain.ErrResidencyDenied):
			writeCoded(w, r, http.StatusForbidden, domain.ErrCodeResidencyDenied, err.Error())
		case errors.Is(err, ErrSAMLUnsupported):
			writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeUnsupported, err.Error())
		case errors.Is(err, ErrTrustPostureBlocked):
			writeCoded(w, r, http.StatusUnauthorized, domain.ErrCodeTrustPostureBlocked, err.Error())
		// A refused support elevation. 401 rather than 403 for the same reason
		// the ingress mismatch above is 401: the caller is not forbidden an
		// action, the context it claimed to act in could not be established.
		//
		// These two codes were declared for exactly this and, until now, were
		// reachable only from the support read/revoke routes.
		case errors.Is(err, domain.ErrSupportContextExpired):
			writeCoded(w, r, http.StatusUnauthorized, domain.ErrCodeBreakGlassExpired, err.Error())
		case errors.Is(err, domain.ErrSupportContextNotFound):
			writeCoded(w, r, http.StatusUnauthorized, domain.ErrCodeBreakGlassRequired, err.Error())
		// Not the caller's fault: support is unwired in this deployment, so
		// the assertion could not be checked either way. 503, not 401.
		case errors.Is(err, domain.ErrSupportContextUnverifiable):
			writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable, err.Error())
		case errors.Is(err, ErrTokenInvalid),
			errors.Is(err, ErrPrincipalInactive),
			errors.Is(err, ErrTenantInactive),
			errors.Is(err, ErrEntityUnauthorized),
			errors.Is(err, ErrNoToken):
			writeCoded(w, r, http.StatusUnauthorized, domain.ErrCodeContextUnresolved, err.Error())
		case errors.Is(err, ErrUpstreamUnavailable):
			writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable, err.Error())
		default:
			writeCoded(w, r, http.StatusInternalServerError, domain.ErrCodeContextUnresolved, "internal error")
		}
		return
	}

	// Tokens must never be cached by an intermediary. Same reasoning as
	// /v1/authenticate: what is returned here is a bearer credential.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, domain.ResolveResponseV2{
		EnvelopeJWT:      result.EnvelopeJWT,
		EvidenceID:       result.EvidenceID,
		SessionContextID: result.SessionContextID,
		ExpiresAt:        result.ExpiresAt.Unix(),
	})
}

// ── GET /v1/context/session/:sessionContextID ────────────────────────────────

// GetSession returns the signed IdentityContextEnvelope for a session.
//
// This route had NO tenant check and NO principal check, and what it returns
// is the envelope JWT itself — the credential every other service on the
// platform trusts. Knowing a session id was therefore enough to obtain a
// working credential for that identity, in any tenant. That is credential
// theft rather than a data leak, which makes it the most severe defect found
// in Priority 2b.
//
// SessionCache.Get takes no tenant, so the scope has to come from the
// session record: GetSessionContext carries TenantID and PrincipalID, and
// both are checked before the JWT is handed over.
//
// A foreign session answers 404, never 403 — a distinct forbidden would let
// a caller enumerate valid session ids, and session ids are exactly what an
// attacker would be probing for here.
func (h *Handler) GetSession(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	// §4: GOV-01 queries are "Read-only; scoped; correlation required".
	// Scoped was enforced here; correlation was enforced by nothing, because
	// the envelope's default write-strict mode admits reads.
	if _, ok := h.requireCorrelation(w, r); !ok {
		return
	}
	sessionContextID := chi.URLParam(r, "sessionContextID")

	sc, err := h.sessions.GetSessionContext(r.Context(), sessionContextID, tenantID)
	if err != nil || sc == nil {
		writeError(w, r, http.StatusNotFound, "session not found or expired")
		return
	}
	if sc.TenantID != tenantID {
		writeError(w, r, http.StatusNotFound, "session not found or expired")
		return
	}
	// Even within the tenant, handing one principal's envelope to another is
	// credential sharing. Own session needs no grant; anyone else's does.
	if !h.authorizeUnlessSelf(w, r, callerPrincipalID, sc.PrincipalID, tenantID, IdentitySessionRead) {
		return
	}

	jwt, err := h.sessions.Get(r.Context(), sessionContextID, tenantID)
	if err != nil {
		writeError(w, r, http.StatusNotFound, "session not found or expired")
		return
	}
	writeJSON(w, http.StatusOK, domain.GetSessionResponse{EnvelopeJWT: jwt})
}

// ── POST /v1/context/session/:sessionContextID/invalidate ────────────────────

// InvalidateSession ends a session.
//
// This route also had no tenant check, so any caller could force-logout any
// principal in any tenant by session id. Two things were wrong at once, and
// the second is easy to miss: the actor recorded against the invalidation
// came from an UNVERIFIED X-Actor-Principal-ID header, so the audit trail
// named whoever the caller claimed to be. A forced logout attributed to an
// arbitrary name is worse than an unattributed one — it implicates someone.
//
// Self-invalidation (logging yourself out) needs no grant; ending someone
// else's session does.
func (h *Handler) InvalidateSession(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	sessionContextID := chi.URLParam(r, "sessionContextID")
	correlationID := r.Header.Get("X-Correlation-ID")

	sc, err := h.sessions.GetSessionContext(r.Context(), sessionContextID, tenantID)
	if err != nil || sc == nil {
		writeError(w, r, http.StatusNotFound, "session not found or expired")
		return
	}
	if sc.TenantID != tenantID {
		writeError(w, r, http.StatusNotFound, "session not found or expired")
		return
	}
	if !h.authorizeUnlessSelf(w, r, callerPrincipalID, sc.PrincipalID, tenantID, IdentitySessionInvalidate) {
		return
	}

	var req domain.InvalidateSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid request body")
		return
	}

	// VALIDATE THE REASON HERE, not in Postgres.
	//
	// It used to travel unchecked to the store, where the
	// session_contexts_invalidation_reason_check constraint refused it and the
	// caller got 500 "failed to invalidate session". A request that names no
	// reason is a bad request, and saying so is the difference between "you
	// left a field out" and "this service is broken".
	//
	// The reason is not decoration: it is what the evidence record says about
	// why a session ended, and it is what a reviewer groups by.
	if !domain.ValidInvalidationReason(req.Reason) {
		writeError(w, r, http.StatusBadRequest,
			`reason is required and must be one of LOGOUT, ADMIN_REVOKE, RISK_ESCALATION, DELEGATION_REVOKED`)
		return
	}

	// The VERIFIED caller is recorded as the actor, not the self-reported
	// header this used to trust.
	if err := h.resolver.InvalidateSession(
		r.Context(), sessionContextID, tenantID, req.Reason, callerPrincipalID, correlationID,
	); err != nil {
		h.log.Error("invalidate session failed", zap.Error(err))
		writeError(w, r, http.StatusInternalServerError, "failed to invalidate session")
		return
	}
	// Ending a session ends the login session the envelope came from, so a
	// refresh token cannot mint a replacement (AU-01). Until 10 Dec 2026 only a
	// LOGOUT did this: an administrator's "End session" was undone by the next
	// refresh. The person's other login sessions are left alone.
	if end := loginSessionEndFor(req.Reason); end != "" && sc.AuthSessionID != "" && h.endLogin != nil {
		if err := h.endLogin(r.Context(), tenantID, sc.AuthSessionID, end, callerPrincipalID, correlationID); err != nil {
			h.log.Error("login session not ended with its session", zap.String("reason", end), zap.Error(err))
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// loginSessionEndFor names the login-session end an invalidation reason
// carries, or "" when the login stays. DELEGATION_REVOKED keeps it: the login
// is still legitimate, only the delegated authority is gone, and the next
// resolve leaves that out.
func loginSessionEndFor(reason domain.InvalidationReason) string {
	switch reason {
	case domain.InvalidationReasonLogout:
		return domain.SessionEndLogout
	case domain.InvalidationReasonAdminRevoke:
		return domain.SessionEndAdminRevoke
	case domain.InvalidationReasonRiskEscalation:
		return domain.SessionEndRiskEscalation
	default:
		return ""
	}
}

// ── GET /v1/principals/:principalID ─────────────────────────────────────────

func (h *Handler) GetPrincipal(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	principalID := chi.URLParam(r, "principalID")
	if !h.authorizeUnlessSelf(w, r, callerPrincipalID, principalID, tenantID, IdentityPrincipalRead) {
		return
	}
	p, err := h.principals.FindByID(r.Context(), principalID, tenantID)
	if err != nil || p == nil {
		writeError(w, r, http.StatusNotFound, "principal not found")
		return
	}
	writeJSONWithETag(w, http.StatusOK, p, p.RecordVersion)
}

// ── GET /v1/principals/:principalID/roles ────────────────────────────────────

func (h *Handler) GetPrincipalRoles(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	principalID := chi.URLParam(r, "principalID")
	if !h.authorizeUnlessSelf(w, r, callerPrincipalID, principalID, tenantID, IdentityPrincipalRead) {
		return
	}
	assignments, err := h.principals.FindActiveRoleAssignments(r.Context(), principalID, tenantID, nil)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "failed to retrieve role assignments")
		return
	}
	writeJSON(w, http.StatusOK, assignments)
}

// ── GET /v1/principals/:principalID/delegations ──────────────────────────────

func (h *Handler) GetPrincipalDelegations(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	principalID := chi.URLParam(r, "principalID")
	if !h.authorizeUnlessSelf(w, r, callerPrincipalID, principalID, tenantID, IdentityPrincipalRead) {
		return
	}
	delegations, err := h.principals.FindActiveDelegations(r.Context(), principalID, tenantID)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "failed to retrieve delegations")
		return
	}
	writeJSON(w, http.StatusOK, delegations)
}

// ── PUT /v1/principals/:principalID/status ───────────────────────────────────
// Status transitions only. No soft-delete per doctrine (data-model §2.11).
// Idempotent — re-applying same status is a no-op at the DB level.

// UpdatePrincipalStatus suspends or reactivates a principal.
//
// This is the only route that gets NO self-exemption, deliberately. The
// authorizeUnlessSelf shortcut is right for reads — everyone legitimately
// reads their own roles — but wrong here in both directions: a suspended
// principal reactivating itself defeats the suspension, and letting anyone
// change their own status makes the control meaningless. Every status change
// requires an explicit grant, including on yourself.
//
// The actor recorded against the change is now the VERIFIED caller. It was
// previously taken from an unverified X-Actor-Principal-ID header, so the
// record of who suspended an account named whoever the caller claimed.
func (h *Handler) UpdatePrincipalStatus(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	principalID := chi.URLParam(r, "principalID")
	correlationID := r.Header.Get("X-Correlation-ID")

	p, err := h.principals.FindByID(r.Context(), principalID, tenantID)
	if err != nil || p == nil {
		writeError(w, r, http.StatusNotFound, "principal not found")
		return
	}

	// Authorization (including the no-self-exemption rule) is decided before
	// the version precondition: a caller who may not touch the aggregate at
	// all hears 403, never 428. The If-Match check only matters once the
	// caller is cleared to act.
	if !h.authorize(w, r, callerPrincipalID, tenantID, IdentityPrincipalStatus) {
		return
	}

	if !h.requireIfMatch(w, r, p.RecordVersion) {
		return
	}

	if h.status == nil {
		// An unconfigured privileged command is unavailable, not silently a
		// row update that tells nobody (see StatusChanger).
		writeError(w, r, http.StatusNotImplemented, "principal status changes are not configured")
		return
	}

	var req domain.UpdateStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid request body")
		return
	}

	if err := h.status.ChangeStatus(
		r.Context(), tenantID, callerPrincipalID, principalID, req.Status, req.Reason, correlationID,
	); err != nil {
		switch {
		case errors.Is(err, lifecycle.ErrInvalid):
			writeError(w, r, http.StatusBadRequest, err.Error())
		case errors.Is(err, lifecycle.ErrForbidden):
			writeCoded(w, r, http.StatusForbidden, "self_status_change", err.Error())
		default:
			h.log.Error("principal status change failed", zap.Error(err))
			writeError(w, r, http.StatusInternalServerError, "failed to update status")
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// ── Helpers ──────────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeJSONWithETag writes a JSON response with an ETag header.
func writeJSONWithETag(w http.ResponseWriter, status int, body any, version int64) {
	apicontract.WriteETag(w, version)
	writeJSON(w, status, body)
}

// requireIfMatch checks the If-Match header and returns false if the request should be rejected.
func (h *Handler) requireIfMatch(w http.ResponseWriter, r *http.Request, currentVersion int64) bool {
	return apicontract.CheckIfMatch(w, r, currentVersion)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeCoded(w, r, status, "", msg)
}

// writeCoded writes an RFC 9457 problem document using the shared apicontract package.
func writeCoded(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	if code == "" {
		code = strings.ToLower(strings.ReplaceAll(http.StatusText(status), " ", "_"))
	}
	p := apicontract.ProblemFor(status, code, msg)
	apicontract.WriteProblem(w, r, p)
}

// Ensure the interfaces defined in interfaces.go are satisfied at compile time.
// The concrete implementations live in their own packages.
var _ PrincipalStore = (*store.PgStore)(nil)

// DurableCache, not the legacy Redis-only Cache: cmd/server/main.go wires
// session.NewDurableCache, and it is the one that carries the tenant scope and
// EvictAllForPrincipal the interface now requires.
var _ SessionCache = (*session.DurableCache)(nil)
var _ RiskSignalCache = (*session.RiskSignalCache)(nil)

// ── POST /v1/authenticate ────────────────────────────────────────────────────
//
// The one endpoint on this service reachable without an identity, and the
// entry point to the whole platform: it exchanges a human's password for the
// bearer token /v1/context/resolve accepts.
//
// It is exempt from the canonical input contract (see EXEMPT_PATHS in
// services/_contract/rollout.sh). The contract's unconditionally mandatory
// fields include X-Tenant-Id and an actor header, and gateway-auth-svc sets
// those only after verifying a signed envelope — which is what this endpoint
// exists to make obtainable. Demanding them here would be circular, and
// satisfiable only by a caller asserting the identity it has not yet proven.
//
// The tenant is therefore taken from the request BODY, not a header. That is
// not a weakening: naming a tenant selects which tenant's principals to search
// and confers nothing. A caller naming a tenant it has no credential in gets
// the same rejection as any other wrong password.
//
// Response: 200 with a bearer token / 400 missing field / 401 invalid
// credentials / 503 unavailable.
func (h *Handler) Authenticate(w http.ResponseWriter, r *http.Request) {
	switch h.authEndpoint {
	case "disabled":
		writeCoded(w, r, http.StatusNotFound, "endpoint_disabled",
			"password login is disabled; use the OAuth authorization code flow at /oauth2/authorize")
		return
	case "internal":
		// IAM §18 prohibits the resource-owner password grant for clients.
		// This route stays for platform tooling over mTLS only (AU-06).
		if h.peerName == nil || h.peerName(r) == "" {
			writeCoded(w, r, http.StatusForbidden, "password_grant_prohibited",
				"clients sign in with the OAuth authorization code flow (/oauth2/authorize); this route is for mTLS platform tooling")
			return
		}
	}
	var req domain.AuthenticateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.CorrelationID == "" {
		req.CorrelationID = r.Header.Get("X-Correlation-ID")
	}
	ip, ok := h.throttle(w, r, "authenticate", req.TenantID)
	if !ok {
		return
	}

	resp, err := h.auth.Authenticate(r.Context(), req)
	if err != nil && h.limiter != nil && (errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrInvalidClient)) {
		h.limiter.Failure(r.Context(), ip, req.TenantID)
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrRequestInvalid):
			writeError(w, r, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrInvalidClient):
			// The OAuth client did not authenticate (R-1). Distinct from a wrong
			// password: it says nothing about the account, and was decided
			// before the account was touched.
			writeCoded(w, r, http.StatusUnauthorized, "invalid_client", "invalid client credentials")
		case errors.Is(err, ErrInvalidCredentials):
			// One message for every rejection reason. See ErrInvalidCredentials
			// — the reason is in access_decision_log and the event stream, not
			// on the wire, so this response cannot be used to enumerate
			// accounts or probe lockout state.
			writeError(w, r, http.StatusUnauthorized, "invalid credentials")
		case errors.Is(err, ErrAuthUnavailable):
			// 503, not 401: the attempt could not be decided. Collapsing the
			// two would report an outage as a wrong password.
			h.log.Error("authentication unavailable", zap.Error(err),
				zap.String("correlation_id", req.CorrelationID))
			writeError(w, r, http.StatusServiceUnavailable, "authentication unavailable")
		default:
			h.log.Error("unexpected authentication error", zap.Error(err))
			writeError(w, r, http.StatusInternalServerError, "internal error")
		}
		return
	}

	// Tokens must never be cached by an intermediary or written to a shared
	// store. Set explicitly rather than relying on any default.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, resp)
}
