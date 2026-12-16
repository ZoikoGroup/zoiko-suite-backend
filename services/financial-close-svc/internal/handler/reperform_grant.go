package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/financial-close-svc/internal/domain"
)

// ACC-14 period reperform grants for BNK-05 BR-17h (CTO directive ZS-BNK05-CTO-001 D3; owner sign-off pending). Off until
// SetReperformGrants is called (FINCLOSE_REPERFORM_GRANTS): every route answers 404 until then.

const (
	// actionReperformGrantIssue issues or revokes a grant: the period authority's call, never the amendment's requester.
	actionReperformGrantIssue = "PERIOD_REPERFORM_GRANT_ISSUE"
	// actionReperformGrantConsume spends one: held by the service identity bank-reconciliation-svc acts as.
	actionReperformGrantConsume = "PERIOD_REPERFORM_GRANT_CONSUME"
)

// ReperformGrantStore is the store surface of the grants (PgStore implements it).
type ReperformGrantStore interface {
	IssueReperformGrant(ctx context.Context, periodID string, req domain.IssueReperformGrantRequest, issuedBy, correlationID string, ttl time.Duration) (*domain.ReperformGrant, error)
	GetReperformGrant(ctx context.Context, grantID string) (*domain.ReperformGrant, error)
	RevokeReperformGrant(ctx context.Context, grantID, revokedBy, reason, correlationID string) (*domain.ReperformGrant, error)
	ConsumeReperformGrant(ctx context.Context, grantID string, req domain.ConsumeReperformGrantRequest, consumedBy, correlationID string) (*domain.ReperformGrantConsumption, error)
}

// SetReperformGrants turns the grant routes on.
func (h *Handler) SetReperformGrants(s ReperformGrantStore) *Handler {
	h.grants = s
	return h
}

func registerReperformGrantRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/close/reperform-grants", func(r chi.Router) {
		r.Get("/{grant_id}", h.GetReperformGrant)
		r.Post("/{grant_id}/revoke", h.RevokeReperformGrant)
		r.Post("/{grant_id}/consume", h.ConsumeReperformGrant)
	})
}

func (h *Handler) grantsEnabled(w http.ResponseWriter) bool {
	if h.grants == nil {
		writeError(w, http.StatusNotFound, "reperform_grants_not_enabled", "period reperform grants are not enabled")
		return false
	}
	return true
}

func (h *Handler) writeGrantErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrGrantNotFound):
		writeError(w, http.StatusNotFound, "grant_not_found", "")
	case errors.Is(err, domain.ErrGrantAlreadyIssued):
		writeError(w, http.StatusConflict, "grant_already_issued", err.Error())
	case errors.Is(err, domain.ErrGrantNotIssuable):
		writeError(w, http.StatusConflict, "period_not_open_for_reperform", err.Error())
	case errors.Is(err, domain.ErrGrantExpired):
		writeError(w, http.StatusConflict, "grant_expired", err.Error())
	case errors.Is(err, domain.ErrGrantConsumed):
		writeError(w, http.StatusConflict, "grant_consumed", err.Error())
	case errors.Is(err, domain.ErrGrantRevoked):
		writeError(w, http.StatusConflict, "grant_revoked", err.Error())
	case errors.Is(err, domain.ErrGrantScopeMismatch):
		writeError(w, http.StatusConflict, "grant_scope_mismatch", err.Error())
	case errors.Is(err, domain.ErrGrantPeriodChanged):
		writeError(w, http.StatusConflict, "grant_period_changed", err.Error())
	case errors.Is(err, domain.ErrGrantIssuerNotIndependent):
		writeError(w, http.StatusForbidden, "grant_issuer_not_independent", err.Error())
	case errors.Is(err, domain.ErrGrantTTLInvalid):
		writeError(w, http.StatusBadRequest, "invalid_ttl", err.Error())
	default:
		h.writeStoreErr(w, err, "period_not_found")
	}
}

// IssueReperformGrant — POST /v1/close/periods/{id}/reperform-grants. PERIOD_REPERFORM_GRANT_ISSUE.
func (h *Handler) IssueReperformGrant(w http.ResponseWriter, r *http.Request) {
	if !h.grantsEnabled(w) {
		return
	}
	var req domain.IssueReperformGrantRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Reason, req.RunID, req.BankAccountID = strings.TrimSpace(req.Reason), strings.TrimSpace(req.RunID), strings.TrimSpace(req.BankAccountID)
	if req.Reason == "" || req.RunID == "" || req.BankAccountID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "bank_account_id, run_id and reason are required")
		return
	}
	ttl := domain.DefaultReperformGrantTTL
	if req.TTLSeconds != 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	if ttl <= 0 || ttl > domain.MaxReperformGrantTTL {
		h.writeGrantErr(w, domain.ErrGrantTTLInvalid)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	periodID := chi.URLParam(r, "id")
	fp, err := h.store.GetFiscalPeriod(r.Context(), periodID)
	if err != nil {
		h.writeStoreErr(w, err, "period_not_found")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, fp.LegalEntityID, actionReperformGrantIssue); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	g, err := h.grants.IssueReperformGrant(r.Context(), periodID, req, principalID, correlationIDOf(r), ttl)
	if err != nil {
		h.writeGrantErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, g)
}

// GetReperformGrant — GET /v1/close/reperform-grants/{grant_id}.
func (h *Handler) GetReperformGrant(w http.ResponseWriter, r *http.Request) {
	if !h.grantsEnabled(w) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	g, err := h.grants.GetReperformGrant(r.Context(), chi.URLParam(r, "grant_id"))
	if err != nil {
		h.writeGrantErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, g.LegalEntityID, actionReperformGrantIssue); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

// RevokeReperformGrant — POST /v1/close/reperform-grants/{grant_id}/revoke {"reason": "..."}.
func (h *Handler) RevokeReperformGrant(w http.ResponseWriter, r *http.Request) {
	if !h.grantsEnabled(w) {
		return
	}
	var req domain.DecideReopenRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "reason is required to revoke a grant")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	grantID := chi.URLParam(r, "grant_id")
	g, err := h.grants.GetReperformGrant(r.Context(), grantID)
	if err != nil {
		h.writeGrantErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, g.LegalEntityID, actionReperformGrantIssue); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	out, err := h.grants.RevokeReperformGrant(r.Context(), grantID, principalID, req.Reason, correlationIDOf(r))
	if err != nil {
		h.writeGrantErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ConsumeReperformGrant — POST /v1/close/reperform-grants/{grant_id}/consume. Service to service (PERIOD_REPERFORM_GRANT_CONSUME
// on the grant's legal entity). Fails closed: any refusal means no authorization.
func (h *Handler) ConsumeReperformGrant(w http.ResponseWriter, r *http.Request) {
	if !h.grantsEnabled(w) {
		return
	}
	var req domain.ConsumeReperformGrantRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.RequestID) == "" || req.LegalEntityID == "" || req.BankAccountID == "" || req.RunID == "" ||
		req.RequestedBy == "" || req.ApprovedBy == "" {
		writeError(w, http.StatusBadRequest, "missing_fields",
			"request_id, legal_entity_id, bank_account_id, run_id, requested_by and approved_by are required")
		return
	}
	if req.Action == "" {
		req.Action = domain.ReperformGrantAction
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	grantID := chi.URLParam(r, "grant_id")
	g, err := h.grants.GetReperformGrant(r.Context(), grantID)
	if err != nil {
		h.writeGrantErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, g.LegalEntityID, actionReperformGrantConsume); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	out, err := h.grants.ConsumeReperformGrant(r.Context(), grantID, req, principalID, correlationIDOf(r))
	if err != nil {
		h.writeGrantErr(w, err)
		return
	}
	status := http.StatusCreated
	if out.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, out)
}
