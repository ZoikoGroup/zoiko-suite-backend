package context

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/sod"
	"zoiko.io/identity-envelope/apicontract"
)

// This file carries the four GOV-01 contract operations that had no
// implementation at all:
//
//	ExplainContextResolution     GET  /v1/context/session/{id}/explain
//	RefreshTenantContextCache    POST /v1/context/cache/refresh
//	InvalidateTenantContext      POST /v1/context/tenant/invalidate
//	AttachSupportContext         POST /v1/context/support
//	                             DELETE /v1/context/support/{id}
//	                             GET  /v1/context/support/{id}
//
// The spec's illustrative contract surface puts these under
// /internal/v1/gov01/..., which is a naming convention for the whole control
// plane rather than a requirement on any one service. They are mounted under
// this service's existing /v1/context/... tree so the estate has one URI
// versioning scheme rather than two, and the operation names are preserved in
// the OpenAPI operationIds where a contract test can actually check them.

// ── ExplainContextResolution ─────────────────────────────────────────────────

// ActionExplainContext guards the explain query.
//
// Reading the account of somebody else's resolution reveals their tenant,
// entity, ingress and trust posture, so it is privileged — but reading your
// OWN is not, for the same reason reading your own roles is not: if it needed
// a grant, every principal would need one and the check would be noise.
const ActionExplainContext = "IDENTITY_CONTEXT_EXPLAIN"

// ExplainContext answers "why did this context resolve the way it did".
//
// The answer is reconstructed from the recorded decision, never re-derived —
// see Explain. An `as_of` query parameter reconstructs the decision's standing
// at an instant, which is what makes "was this session live at 14:05?" a
// question with an evidenced answer rather than an inference.
func (h *Handler) ExplainContext(w http.ResponseWriter, r *http.Request) {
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
	if err != nil {
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
			"could not read the session record")
		return
	}
	if sc == nil || sc.TenantID != tenantID {
		// 404 rather than 403 for a foreign session — a distinct forbidden
		// would confirm the id exists, and session ids are what an attacker
		// probes for.
		writeCoded(w, r, http.StatusNotFound, domain.ErrCodeContextUnresolved, "session not found")
		return
	}
	if !h.authorizeUnlessSelf(w, r, callerPrincipalID, sc.PrincipalID, tenantID, ActionExplainContext) {
		return
	}

	asOf := time.Now().UTC()
	if raw := r.URL.Query().Get("as_of"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeContextUnresolved,
				"as_of must be an RFC3339 timestamp")
			return
		}
		asOf = parsed.UTC()
	}

	writeJSON(w, http.StatusOK, Explain(sc, asOf))
}

// ── RefreshTenantContextCache ────────────────────────────────────────────────

// RefreshContextCache drops this service's cached routing hints for the
// caller's tenant.
//
// Scoped to the caller's own verified tenant, with no "all tenants" form. A
// single caller invalidating the entire estate's context cache is a
// denial-of-service primitive wearing a maintenance command's clothes.
func (h *Handler) RefreshContextCache(w http.ResponseWriter, r *http.Request) {
	if h.cache == nil {
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable,
			"context cache commands are not configured in this deployment")
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	// Under a support grant this is the one command the grant allows: it is
	// asked with the grant's subject named.
	if !h.authorizeForGrantSubject(w, r, callerPrincipalID, tenantID, ActionRefreshContextCache) {
		return
	}

	var req domain.RefreshCacheRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeContextUnresolved, "invalid request body")
		return
	}
	if req.CorrelationID == "" {
		req.CorrelationID = r.Header.Get("X-Correlation-ID")
	}

	resp, err := h.cache.Refresh(r.Context(), tenantID, req, callerPrincipalID)
	if err != nil {
		h.log.Error("refresh tenant context cache failed", zap.Error(err))
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
			"could not refresh the context cache")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ── InvalidateTenantContext ──────────────────────────────────────────────────

// InvalidateTenantContext revokes every live session in the caller's tenant.
//
// A separate route and a separate authorization action from the per-session
// invalidate, deliberately: "log one user out" and "log an entire tenant out"
// are not the same decision and must not share a permission.
//
// No self-exemption applies. Unlike reading your own session, there is no
// sense in which revoking a whole tenant is an ordinary self-service action.
func (h *Handler) InvalidateTenantContext(w http.ResponseWriter, r *http.Request) {
	if h.cache == nil {
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable,
			"context cache commands are not configured in this deployment")
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, callerPrincipalID, tenantID, ActionInvalidateTenantContext) {
		return
	}

	var req domain.InvalidateTenantContextRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeContextUnresolved, "invalid request body")
		return
	}
	if req.CorrelationID == "" {
		req.CorrelationID = r.Header.Get("X-Correlation-ID")
	}

	resp, err := h.cache.InvalidateTenant(r.Context(), tenantID, req, callerPrincipalID)
	if err != nil {
		if errors.Is(err, ErrRequestInvalid) {
			writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeContextUnresolved, err.Error())
			return
		}
		h.log.Error("tenant context invalidation failed", zap.Error(err))
		// resp is non-nil on a PARTIAL revocation and carries the count that
		// did succeed. Returning it with a 207-equivalent 500 body is more
		// useful than a bare error: those sessions really are revoked, and a
		// caller who assumed otherwise would re-run a command that logs
		// everybody out twice.
		if resp != nil {
			p := apicontract.ProblemFor(http.StatusInternalServerError, domain.ErrCodeUpstreamUnavailable,
				"tenant invalidation incomplete")
			p.Extra = map[string]any{"sessions_revoked": resp.SessionsRevoked}
			apicontract.WriteProblem(w, r, p)
			return
		}
		writeCoded(w, r, http.StatusInternalServerError, domain.ErrCodeUpstreamUnavailable,
			"tenant invalidation failed")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ── AttachSupportContext (privileged) ────────────────────────────────────────

// AttachSupportContext grants a scoped, time-limited, independently-approved
// elevation into a customer tenant.
//
// The ONE privileged command GOV-01's contract names, and the one place in
// this service where a principal from outside a tenant is deliberately given
// standing inside it. Every control the spec's break-glass invariant lists is
// enforced before the write: scope, a bounded TTL, an independent approver, a
// reason code, a justification long enough to read, a ticket reference, an
// authorization grant, and a segregation-of-duties check.
//
// What it does NOT do is grant permissions. See SupportService.
func (h *Handler) AttachSupportContext(w http.ResponseWriter, r *http.Request) {
	if h.support == nil {
		// 501 rather than a permissive default. An unconfigured privileged
		// command should be unavailable, never silently open.
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable,
			"support context is not configured in this deployment")
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	var req domain.AttachSupportContextRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeContextUnresolved, "invalid request body")
		return
	}
	if req.CorrelationID == "" {
		req.CorrelationID = r.Header.Get("X-Correlation-ID")
	}

	// AUTHORIZATION IS SCOPED TO THE TARGET TENANT, not the caller's own.
	//
	// This is the one route where those differ and the difference is the whole
	// point: a support engineer lives in the support tenant and is asking for
	// standing in a customer's. Checking the grant against their own tenant
	// would ask whether they may attach support contexts AT HOME, which every
	// support engineer may, and would authorize an elevation into any tenant
	// on the platform.
	if req.TenantID == "" {
		writeCoded(w, r, http.StatusBadRequest, domain.ErrCodeContextUnresolved, "tenant_id is required")
		return
	}
	if !h.authorize(w, r, callerPrincipalID, req.TenantID, ActionAttachSupportContext) {
		return
	}

	sc, err := h.support.Attach(r.Context(), req, callerPrincipalID)
	if err != nil {
		h.writeSupportError(w, r, err, req.CorrelationID)
		return
	}

	// 202: a request, not a grant. It is live only once the named approver
	// approves it (POST /v1/context/support/{id}/approve).
	writeJSON(w, http.StatusAccepted, domain.AttachSupportContextResponse{
		SupportContextID: sc.SupportContextID,
		ApprovalStatus:   sc.ApprovalStatus,
		ExpiresAt:        sc.ExpiresAt,
		EvidenceID:       sc.EvidenceID,
	})
}

// ActionApproveSupportContext guards approving a support request. Its own
// action: holding the right to REQUEST an elevation must not imply the right
// to APPROVE one, or one grant would make a principal both halves of the
// maker-checker pair.
const ActionApproveSupportContext = "IDENTITY_SUPPORT_CONTEXT_APPROVE"

// ApproveSupportContext is the approver's own call (S1-1 / R-2). Scoped to the
// TARGET tenant, like attach; the caller must be the approver the request
// names, and never its requester or grantee.
func (h *Handler) ApproveSupportContext(w http.ResponseWriter, r *http.Request) {
	if h.support == nil {
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable,
			"support context is not configured in this deployment")
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, callerPrincipalID, tenantID, ActionApproveSupportContext) {
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")

	// Check If-Match for mutations of existing aggregates
	supportContextID := chi.URLParam(r, "supportContextID")
	sc, err := h.support.store.FindSupportContext(r.Context(), supportContextID, tenantID)
	if err != nil {
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
			"could not read the support context")
		return
	}
	if sc == nil {
		writeCoded(w, r, http.StatusNotFound, domain.ErrCodeBreakGlassRequired, "support context not found")
		return
	}
	// Refusal checks before the version precondition: a caller who may not
	// approve hears 403, never 428. These mirror SupportService.Approve so the
	// handler and the service agree on who may approve; the service re-checks
	// them before the write.
	if sc.RequestedByPrincipalID == callerPrincipalID || sc.SupportPrincipalID == callerPrincipalID {
		writeCoded(w, r, http.StatusForbidden, domain.ErrCodeSoDConflict,
			"a support context may not be approved by its requester or grantee")
		return
	}
	// A self-service request names no approver (000028): any caller
	// authorised above for IDENTITY_SUPPORT_CONTEXT_APPROVE may approve it.
	if sc.ApproverPrincipalID != "" && sc.ApproverPrincipalID != callerPrincipalID {
		writeCoded(w, r, http.StatusForbidden, domain.ErrCodeAuthorizationDenied,
			"only the named approver may approve")
		return
	}
	// A self-service request's helper must still be a support agent: the role
	// may have been removed since the person asked.
	if sc.SubjectPrincipalID != nil && *sc.SubjectPrincipalID == sc.RequestedByPrincipalID {
		agent, err := h.isSupportAgent(r, sc.SupportPrincipalID, tenantID)
		if err != nil {
			writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
				"could not check whether the helper is still a support agent")
			return
		}
		if !agent {
			writeCoded(w, r, http.StatusUnprocessableEntity, "support_helper_not_eligible",
				"the helper is no longer a support agent; the person must ask again")
			return
		}
	}
	if !h.requireIfMatch(w, r, sc.RecordVersion) {
		return
	}

	sc, err = h.support.Approve(r.Context(), supportContextID, tenantID, callerPrincipalID, correlationID)
	if err != nil {
		h.writeSupportError(w, r, err, correlationID)
		return
	}
	writeJSONWithETag(w, http.StatusOK, domain.AttachSupportContextResponse{
		SupportContextID: sc.SupportContextID,
		ApprovalStatus:   sc.ApprovalStatus,
		ExpiresAt:        sc.ExpiresAt,
		EvidenceID:       sc.EvidenceID,
	}, sc.RecordVersion)
}

// GetSupportContext reads one grant, for the console that displays it and the
// reviewer who reconciles it.
func (h *Handler) GetSupportContext(w http.ResponseWriter, r *http.Request) {
	if h.support == nil {
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable,
			"support context is not configured in this deployment")
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, callerPrincipalID, tenantID, ActionAttachSupportContext) {
		return
	}

	supportContextID := chi.URLParam(r, "supportContextID")
	sc, err := h.support.store.FindSupportContext(r.Context(), supportContextID, tenantID)
	if err != nil {
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
			"could not read the support context")
		return
	}
	if sc == nil {
		writeCoded(w, r, http.StatusNotFound, domain.ErrCodeBreakGlassRequired, "support context not found")
		return
	}
	writeJSONWithETag(w, http.StatusOK, sc, sc.RecordVersion)
}

// RevokeSupportContext ends an elevation early.
//
// Guarded by its own, weaker action. Revoking is de-escalation: requiring the
// same grant to END a support session as to START one means the person who
// notices a problem may be unable to stop it.
func (h *Handler) RevokeSupportContext(w http.ResponseWriter, r *http.Request) {
	if h.support == nil {
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable,
			"support context is not configured in this deployment")
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, callerPrincipalID, tenantID, ActionRevokeSupportContext) {
		return
	}

	supportContextID := chi.URLParam(r, "supportContextID")
	correlationID := r.Header.Get("X-Correlation-ID")

	// Check If-Match for mutations of existing aggregates
	sc, err := h.support.store.FindSupportContext(r.Context(), supportContextID, tenantID)
	if err != nil {
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
			"could not read the support context")
		return
	}
	if sc == nil {
		writeCoded(w, r, http.StatusNotFound, domain.ErrCodeBreakGlassRequired, "support context not found")
		return
	}
	if !h.requireIfMatch(w, r, sc.RecordVersion) {
		return
	}

	var req domain.RevokeSupportContextRequest
	// An empty body is fine here — a revocation with no stated reason still
	// beats one that did not happen because the caller forgot a payload.
	_ = json.NewDecoder(r.Body).Decode(&req)

	if err := h.support.Revoke(r.Context(), supportContextID, tenantID, req.Reason, callerPrincipalID, correlationID); err != nil {
		if errors.Is(err, domain.ErrSupportContextNotFound) {
			writeCoded(w, r, http.StatusNotFound, domain.ErrCodeBreakGlassRequired, "support context not found")
			return
		}
		h.log.Error("support context revocation failed", zap.Error(err))
		writeCoded(w, r, http.StatusInternalServerError, domain.ErrCodeUpstreamUnavailable,
			"could not revoke the support context")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ReviewSupportContext records that a human reconciled an elapsed elevation.
//
// §1 requires break-glass to be "followed by reconciliation/review". The
// reconciler goroutine reports what is pending; this is how a reviewer closes
// one. Without it MarkSupportContextReviewed was reachable from no route, so
// reviewed_at could never be set by anything and the pending list could only
// ever grow — a report nobody could act on through the API.
//
// Self-review is refused. The grantee and the approver both have an interest
// in the elevation being found legitimate, and §1's independence requirement
// is worth exactly as much as its enforcement.
func (h *Handler) ReviewSupportContext(w http.ResponseWriter, r *http.Request) {
	if h.support == nil {
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable,
			"support context is not configured in this deployment")
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	callerPrincipalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, callerPrincipalID, tenantID, ActionReviewSupportContext) {
		return
	}

	supportContextID := chi.URLParam(r, "supportContextID")

	sc, err := h.support.store.FindSupportContext(r.Context(), supportContextID, tenantID)
	if err != nil {
		h.log.Error("support context lookup failed", zap.Error(err))
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
			"could not read the support context")
		return
	}
	if sc == nil {
		writeCoded(w, r, http.StatusNotFound, domain.ErrCodeBreakGlassRequired, "support context not found")
		return
	}
	if sc.SupportPrincipalID == callerPrincipalID || sc.ApproverPrincipalID == callerPrincipalID {
		writeCoded(w, r, http.StatusForbidden, domain.ErrCodeSoDConflict,
			"a support context may not be reviewed by its grantee or its approver")
		return
	}

	if err := h.support.MarkReviewed(r.Context(), supportContextID, tenantID, callerPrincipalID, r.Header.Get("X-Correlation-ID")); err != nil {
		h.log.Error("support context review failed", zap.Error(err))
		writeCoded(w, r, http.StatusInternalServerError, domain.ErrCodeUpstreamUnavailable,
			"could not record the review")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeSupportError maps the support service's failures to stable codes.
//
// The mapping is where the stable error catalogue earns its keep: a caller
// refused for a TTL that is too long, a missing approver and a segregation
// conflict all need different responses from the operator, and all three used
// to be indistinguishable message strings.
func (h *Handler) writeSupportError(w http.ResponseWriter, r *http.Request, err error, correlationID string) {
	switch {
	case errors.Is(err, sod.ErrConflict) && errors.Is(err, domain.ErrSupportSelfApproval):
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusForbidden,
			Code:   domain.ErrCodeSoDConflict,
			Detail: err.Error(),
		})
	case errors.Is(err, sod.ErrConflict):
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusConflict,
			Code:   domain.ErrCodeSoDConflict,
			Detail: err.Error(),
		})
	case errors.Is(err, domain.ErrSupportNotApprover):
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusForbidden,
			Code:   domain.ErrCodeAuthorizationDenied,
			Detail: err.Error(),
		})
	case errors.Is(err, domain.ErrSupportNotPending):
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusConflict,
			Code:   domain.ErrCodeBreakGlassRequired,
			Detail: err.Error(),
		})
	case errors.Is(err, domain.ErrSupportApprovalLapsed):
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusConflict,
			Code:   domain.ErrCodeBreakGlassExpired,
			Detail: err.Error(),
		})
	case errors.Is(err, domain.ErrSupportContextNotFound):
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusNotFound,
			Code:   domain.ErrCodeBreakGlassRequired,
			Detail: err.Error(),
		})
	case errors.Is(err, sod.ErrUnavailable):
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusServiceUnavailable,
			Code:   domain.ErrCodeUpstreamUnavailable,
			Detail: "segregation of duties could not be evaluated — refusing to grant",
		})
	case errors.Is(err, domain.ErrSupportSelfApproval),
		errors.Is(err, domain.ErrSupportTTLExceeded),
		errors.Is(err, ErrRequestInvalid):
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusBadRequest,
			Code:   domain.ErrCodeBreakGlassRequired,
			Detail: err.Error(),
		})
default:
		h.log.Error("attach support context failed", zap.Error(err))
		apicontract.WriteProblem(w, r, apicontract.Problem{
			Status: http.StatusInternalServerError,
			Code:   domain.ErrCodeUpstreamUnavailable,
			Detail: "could not attach the support context",
		})
	}
}

// VerifyRevocation is POST /v1/internal/revocation/verify.
// Called by gateway-auth-svc /verify when it confirms a session is revoked.
// Body: { "session_context_id": "...", "tenant_id": "...", "revoked_at": "RFC3339", "reason": "..." }
// This records the revocation lag for IAM-8 SLO measurement.
func (h *Handler) VerifyRevocation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionContextID string                     `json:"session_context_id"`
		TenantID         string                     `json:"tenant_id"`
		RevokedAt        string                     `json:"revoked_at"`
		Reason           domain.InvalidationReason `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeCoded(w, r, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	if req.SessionContextID == "" || req.TenantID == "" || req.RevokedAt == "" {
		writeCoded(w, r, http.StatusBadRequest, "invalid_request", "session_context_id, tenant_id, revoked_at are required")
		return
	}
	revokedAt, err := time.Parse(time.RFC3339, req.RevokedAt)
	if err != nil {
		writeCoded(w, r, http.StatusBadRequest, "invalid_request", "revoked_at must be RFC3339")
		return
}
	if h.metrics != nil {
		h.metrics.ObserveRevocationLag(revokedAt, req.Reason)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "recorded"})
}
