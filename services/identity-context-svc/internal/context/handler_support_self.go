package context

// Self-service support routes (11 Dec 2026):
//
//	POST /v1/me/support-requests                       ask for help for yourself
//	GET  /v1/me/support-requests                       your requests, as subject or helper
//	POST /v1/me/support-requests/{supportContextID}/end   end one (subject or helper)
//	GET  /v1/me/support-agents                         who you can ask
//
// The caller is the verified envelope's principal (Authorization: Bearer),
// never X-Principal-Id: these routes act on "me", so a header naming someone
// else must not make them act on someone else.

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/store"
)

// supportAgentCandidates caps how many principals GET /v1/me/support-agents
// asks authorization-svc about. Known limit: a tenant with more humans needs a
// "holders of an action" query from authorization-svc instead.
const supportAgentCandidates = 200

// mySupportItem is one row of GET /v1/me/support-requests.
type mySupportItem struct {
	domain.SupportContext
	// MyRole is "subject" (you asked for help) or "helper" (you were asked).
	MyRole string `json:"my_role"`
	// The two people's names, so each side sees who the other is without a
	// principal read (a support agent holds none).
	SubjectName string `json:"subject_name,omitempty"`
	HelperName  string `json:"helper_name,omitempty"`
}

type supportAgent struct {
	PrincipalID string `json:"principal_id"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email,omitempty"`
}

// RequestSupportForMe is POST /v1/me/support-requests.
func (h *Handler) RequestSupportForMe(w http.ResponseWriter, r *http.Request) {
	if !h.supportWired(w, r) {
		return
	}
	c, ok := h.mfaCaller(w, r)
	if !ok {
		return
	}
	// Each request streams a HIGH alert and lands in the approvers' queue.
	if _, ok := h.throttle(w, r, "support_request_self", c.Principal.TenantID); !ok {
		return
	}
	var req SelfSupportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.CorrelationID == "" {
		req.CorrelationID = r.Header.Get("X-Correlation-ID")
	}
	tenantID, callerID := c.Principal.TenantID, c.Principal.PrincipalID
	sc, err := h.support.RequestForSelf(r.Context(), tenantID, callerID, req, func(helper string) (bool, error) {
		return h.isSupportAgent(r, helper, tenantID)
	})
	switch {
	case errors.Is(err, domain.ErrSupportHelperNotEligible):
		writeCoded(w, r, http.StatusUnprocessableEntity, "support_helper_not_eligible",
			"the chosen helper is not a support agent")
		return
	case errors.Is(err, domain.ErrSupportHelperIsSelf):
		writeCoded(w, r, http.StatusBadRequest, "support_helper_is_self", "you cannot be your own support helper")
		return
	case errors.Is(err, ErrAuthzUnavailable):
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
			"could not check whether the helper is a support agent")
		return
	case err != nil:
		h.writeSupportError(w, r, err, req.CorrelationID)
		return
	}
	writeJSON(w, http.StatusAccepted, sc)
}

// ListMySupport is GET /v1/me/support-requests.
func (h *Handler) ListMySupport(w http.ResponseWriter, r *http.Request) {
	if !h.supportWired(w, r) {
		return
	}
	c, ok := h.mfaCaller(w, r)
	if !ok {
		return
	}
	rows, err := h.support.ListMine(r.Context(), c.Principal.TenantID, c.Principal.PrincipalID)
	if err != nil {
		h.log.Error("list my support requests failed", zap.Error(err))
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable, "could not read your support requests")
		return
	}
	names := map[string]string{}
	nameOf := func(id string) string {
		if id == "" || h.principals == nil {
			return ""
		}
		if n, ok := names[id]; ok {
			return n
		}
		p, err := h.principals.FindByID(r.Context(), id, c.Principal.TenantID)
		if err != nil || p == nil {
			names[id] = ""
			return ""
		}
		names[id] = p.DisplayName
		return p.DisplayName
	}
	items := make([]mySupportItem, 0, len(rows))
	for _, sc := range rows {
		role := "helper"
		subject := ""
		if sc.SubjectPrincipalID != nil {
			subject = *sc.SubjectPrincipalID
		}
		if subject == c.Principal.PrincipalID {
			role = "subject"
		}
		items = append(items, mySupportItem{SupportContext: sc, MyRole: role,
			SubjectName: nameOf(subject), HelperName: nameOf(sc.SupportPrincipalID)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// EndMySupport is POST /v1/me/support-requests/{supportContextID}/end.
func (h *Handler) EndMySupport(w http.ResponseWriter, r *http.Request) {
	if !h.supportWired(w, r) {
		return
	}
	c, ok := h.mfaCaller(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "supportContextID")
	err := h.support.End(r.Context(), c.Principal.TenantID, id, c.Principal.PrincipalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.writeSupportError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"support_context_id": id, "ended": true})
}

// ListSupportAgents is GET /v1/me/support-agents: the active people in the
// caller's tenant, other than the caller, who hold the support agent action.
func (h *Handler) ListSupportAgents(w http.ResponseWriter, r *http.Request) {
	c, ok := h.mfaCaller(w, r)
	if !ok {
		return
	}
	if h.console == nil {
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable, "the principal list is not wired")
		return
	}
	tenantID := c.Principal.TenantID
	people, err := h.console.ListPrincipalsPage(r.Context(), tenantID, store.PrincipalListFilter{
		Status: string(domain.PrincipalStatusActive), PrincipalType: string(domain.PrincipalTypeHuman),
	}, 0, supportAgentCandidates)
	if err != nil {
		h.log.Error("support agents: principal list failed", zap.Error(err))
		writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable, "could not read the people list")
		return
	}
	agents := make([]supportAgent, 0)
	for _, p := range people {
		if p.PrincipalID == c.Principal.PrincipalID {
			continue
		}
		ok, err := h.isSupportAgent(r, p.PrincipalID, tenantID)
		if err != nil {
			writeCoded(w, r, http.StatusServiceUnavailable, domain.ErrCodeUpstreamUnavailable,
				"could not check who the support agents are")
			return
		}
		if ok {
			agents = append(agents, supportAgent{PrincipalID: p.PrincipalID, DisplayName: p.DisplayName, Email: p.Email})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": agents})
}

// ErrAuthzUnavailable: the support agent check could not be answered.
var ErrAuthzUnavailable = errors.New("authorization service unavailable")

// isSupportAgent asks authorization-svc whether principalID holds the support
// agent action at the caller's legal entity. A refusal is "no"; any other
// failure is an error, never a guessed answer.
func (h *Handler) isSupportAgent(r *http.Request, principalID, tenantID string) (bool, error) {
	err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityOf(r), ActionSupportSessionWork, tenantID)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, domain.ErrAuthorizationDenied):
		return false, nil
	default:
		h.log.Error("support agent check failed", zap.String("principal_id", principalID), zap.Error(err))
		return false, ErrAuthzUnavailable
	}
}

func (h *Handler) supportWired(w http.ResponseWriter, r *http.Request) bool {
	if h.support == nil {
		writeCoded(w, r, http.StatusNotImplemented, domain.ErrCodeUpstreamUnavailable,
			"support context is not configured in this deployment")
		return false
	}
	return true
}
