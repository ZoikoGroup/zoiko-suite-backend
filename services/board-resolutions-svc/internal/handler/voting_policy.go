package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/evidencereq"
)

// Permissions added by Q10 (voting policy, entitlement snapshot, verified identity binding). They are not registered
// centrally by this service; see the report that accompanies the change.
const (
	actionVotingPolicyCreate  = "VOTING_POLICY_CREATE"
	actionVotingPolicyApprove = "VOTING_POLICY_APPROVE"
	actionVotingPolicyRetire  = "VOTING_POLICY_RETIRE"

	actionIdentityBindingRecord = "IDENTITY_BINDING_RECORD"
	actionIdentityBindingVerify = "IDENTITY_BINDING_VERIFY"
	actionIdentityBindingRevoke = "IDENTITY_BINDING_REVOKE"
	actionIdentityBindingRead   = "IDENTITY_BINDING_READ"
)

func registerVotingPolicyRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/voting-policies", func(r chi.Router) {
		r.Post("/", h.CreateVotingPolicy)
		r.Get("/", h.ListVotingPolicies)
		r.Get("/{id}", h.GetVotingPolicy)
		r.Post("/{id}/approve", h.ApproveVotingPolicy)
		r.Post("/{id}/retire", h.RetireVotingPolicy)
	})
	r.Route("/v1/identity-bindings", func(r chi.Router) {
		r.Post("/", h.RecordIdentityBinding)
		r.Get("/", h.ListIdentityBindings)
		r.Get("/{id}", h.GetIdentityBinding)
		r.Post("/{id}/verify", h.VerifyIdentityBinding)
		r.Post("/{id}/revoke", h.RevokeIdentityBinding)
	})
}

// codedStatus is the HTTP status of each stable machine code.
func codedStatus(code string) int {
	switch code {
	case domain.CodePolicyInvalid, domain.CodeInvalidEntitlement, domain.CodeEntitlementRequired:
		return http.StatusBadRequest
	case domain.CodeProxyNotAuthorized, domain.CodeConflictedVoterBlocked, domain.CodeNotIndependent:
		return http.StatusForbidden
	case domain.CodeNotFound:
		return http.StatusNotFound
	case domain.CodeDuplicateBallot, domain.CodeControlledRestartRequired, domain.CodeVotingNotOpen,
		domain.CodeInvalidState, domain.CodeExternalAdoptionState:
		return http.StatusConflict
	}
	// voting_policy_required, voting_policy_not_approved, voting_policy_not_applicable, voting_policy_changed,
	// identity_binding_unverified, entitlement_snapshot_required, stale_register, register_not_verified,
	// entitlement_not_found, entitlement_not_eligible, proxies_not_permitted, proposal_text_changed,
	// entitlement_snapshot_changed: the request is well formed but the state refuses it.
	return http.StatusUnprocessableEntity
}

func writeCoded(w http.ResponseWriter, ce *domain.CodedError) {
	writeJSON(w, codedStatus(ce.Code), map[string]string{"error": ce.Msg, "code": ce.Code})
}

// gateEvidence is the evidence-sufficiency gate every evidence-gated command goes through. Each call without a
// caller-supplied X-Correlation-ID is a distinct attempt (see CloseVoting for why).
func (h *Handler) gateEvidence(w http.ResponseWriter, r *http.Request, tenantID, legalEntityID, domainCode, action, principalID string, artifacts []evidencereq.Artifact) bool {
	corr := r.Header.Get("X-Correlation-ID")
	if corr == "" {
		corr = action + "-" + uuid.New().String()
	}
	if err := h.evidenceReq.EvaluateSufficient(r.Context(), tenantID, legalEntityID, domainCode, action, corr, principalID, artifacts); err != nil {
		h.writeEvidenceErr(w, err)
		return false
	}
	return true
}

func (h *Handler) base(w http.ResponseWriter, r *http.Request) (principalID, tenantID string, ok bool) {
	if principalID, ok = h.requirePrincipal(w, r); !ok {
		return
	}
	tenantID, ok = h.requireTenant(w, r)
	return
}

// ---------------------------------------------------------------- policies

func (h *Handler) CreateVotingPolicy(w http.ResponseWriter, r *http.Request) {
	principalID, tenantID, ok := h.base(w, r)
	if !ok {
		return
	}
	var req domain.CreateVotingPolicyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if !requireSelfAttribution(w, "authored_by", req.AuthoredBy, principalID) {
		return
	}
	if req.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionVotingPolicyCreate); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	p, err := h.store.CreateVotingPolicy(r.Context(), principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to create voting policy", err)
		return
	}
	h.publish(r.Context(), "voting_policy.created", p.PolicyID, tenantID, p.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), p)
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handler) ListVotingPolicies(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.base(w, r); !ok {
		return
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	ps, err := h.store.ListVotingPolicies(r.Context(), domain.VotingPolicyFilter{
		LegalEntityID: q.Get("legal_entity_id"), Status: q.Get("status"), DecisionType: q.Get("decision_type"),
		PolicyKey: q.Get("policy_key"), Limit: limit, Offset: offset,
	})
	if err != nil {
		h.writeStoreErr(w, "failed to list voting policies", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"policies": ps, "total": len(ps), "limit": limit, "offset": offset})
}

func (h *Handler) GetVotingPolicy(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.base(w, r); !ok {
		return
	}
	p, err := h.store.GetVotingPolicy(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeStoreErr(w, "failed to get voting policy", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) loadPolicyAuthorized(w http.ResponseWriter, r *http.Request, action string) (id, principalID, tenantID string, p *domain.VotingPolicy, ok bool) {
	id = chi.URLParam(r, "id")
	if principalID, tenantID, ok = h.base(w, r); !ok {
		return
	}
	p, err := h.store.GetVotingPolicy(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get voting policy", err)
		return "", "", "", nil, false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, p.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", "", "", nil, false
	}
	return id, principalID, tenantID, p, true
}

// ApproveVotingPolicy is maker-checker: the approver is never the author, and approval is evidence-gated.
func (h *Handler) ApproveVotingPolicy(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadPolicyAuthorized(w, r, actionVotingPolicyApprove)
	if !ok {
		return
	}
	var req domain.ApproveVotingPolicyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.ApprovalEvidenceRef == "" {
		writeError(w, http.StatusBadRequest, "approval_evidence_ref is required")
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	if existing.AuthoredBy == principalID {
		writeError(w, http.StatusForbidden, domain.ErrSelfApprovalNotAllowed.Error())
		return
	}
	if !h.gateEvidence(w, r, tenantID, existing.LegalEntityID, "GOVERNANCE", actionVotingPolicyApprove, principalID,
		[]evidencereq.Artifact{{EvidenceType: "SUPPORTING_DOCUMENT", ReferenceID: req.ApprovalEvidenceRef}}) {
		return
	}
	p, err := h.store.ApproveVotingPolicy(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to approve voting policy", err)
		return
	}
	h.publish(r.Context(), "voting_policy.approved", id, tenantID, p.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), p)
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) RetireVotingPolicy(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, _, ok := h.loadPolicyAuthorized(w, r, actionVotingPolicyRetire)
	if !ok {
		return
	}
	var req domain.RetireVotingPolicyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	p, err := h.store.RetireVotingPolicy(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to retire voting policy", err)
		return
	}
	h.publish(r.Context(), "voting_policy.retired", id, tenantID, p.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), p)
	writeJSON(w, http.StatusOK, p)
}

// ---------------------------------------------------------------- identity bindings

func (h *Handler) RecordIdentityBinding(w http.ResponseWriter, r *http.Request) {
	principalID, tenantID, ok := h.base(w, r)
	if !ok {
		return
	}
	var req domain.RecordIdentityBindingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionIdentityBindingRecord); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	b, err := h.store.RecordIdentityBinding(r.Context(), principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to record identity binding", err)
		return
	}
	h.publish(r.Context(), "identity_binding.recorded", b.BindingID, tenantID, b.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), b)
	writeJSON(w, http.StatusCreated, b)
}

func (h *Handler) ListIdentityBindings(w http.ResponseWriter, r *http.Request) {
	principalID, _, ok := h.base(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	limit, offset, ok := parsePaging(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionIdentityBindingRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	bs, err := h.store.ListIdentityBindings(r.Context(), domain.IdentityBindingFilter{
		LegalEntityID: entity, PartyID: q.Get("party_id"), PrincipalID: q.Get("principal_id"), Limit: limit, Offset: offset,
	})
	if err != nil {
		h.writeStoreErr(w, "failed to list identity bindings", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"bindings": bs, "total": len(bs), "limit": limit, "offset": offset})
}

func (h *Handler) loadBindingAuthorized(w http.ResponseWriter, r *http.Request, action string) (id, principalID, tenantID string, b *domain.IdentityBinding, ok bool) {
	id = chi.URLParam(r, "id")
	if principalID, tenantID, ok = h.base(w, r); !ok {
		return
	}
	b, err := h.store.GetIdentityBinding(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get identity binding", err)
		return "", "", "", nil, false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, b.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", "", "", nil, false
	}
	return id, principalID, tenantID, b, true
}

func (h *Handler) GetIdentityBinding(w http.ResponseWriter, r *http.Request) {
	_, _, _, b, ok := h.loadBindingAuthorized(w, r, actionIdentityBindingRead)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// VerifyIdentityBinding is the independent attestation that a canonical party is the stated human principal (or that
// the principal is the party's authorized representative). It is evidence-gated, and the verifier is never the
// person who recorded the mapping nor the principal it binds.
func (h *Handler) VerifyIdentityBinding(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadBindingAuthorized(w, r, actionIdentityBindingVerify)
	if !ok {
		return
	}
	var req domain.VerifyIdentityBindingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.VerificationEvidenceRef == "" {
		writeError(w, http.StatusBadRequest, "verification_evidence_ref is required")
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	if principalID == existing.RecordedBy || principalID == existing.PrincipalID {
		writeError(w, http.StatusForbidden, domain.ErrSelfApprovalNotAllowed.Error())
		return
	}
	if !h.gateEvidence(w, r, tenantID, existing.LegalEntityID, "GOVERNANCE", actionIdentityBindingVerify, principalID,
		[]evidencereq.Artifact{{EvidenceType: "SUPPORTING_DOCUMENT", ReferenceID: req.VerificationEvidenceRef}}) {
		return
	}
	b, err := h.store.VerifyIdentityBinding(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to verify identity binding", err)
		return
	}
	h.publish(r.Context(), "identity_binding.verified", id, tenantID, b.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), b)
	writeJSON(w, http.StatusOK, b)
}

func (h *Handler) RevokeIdentityBinding(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, _, ok := h.loadBindingAuthorized(w, r, actionIdentityBindingRevoke)
	if !ok {
		return
	}
	var req domain.RevokeIdentityBindingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	b, err := h.store.RevokeIdentityBinding(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to revoke identity binding", err)
		return
	}
	h.publish(r.Context(), "identity_binding.revoked", id, tenantID, b.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), b)
	writeJSON(w, http.StatusOK, b)
}

// isCoded reports whether err is a stable-coded refusal.
func isCoded(err error) (*domain.CodedError, bool) {
	var ce *domain.CodedError
	if errors.As(err, &ce) {
		return ce, true
	}
	return nil, false
}

// certifiedResponse is the answer to a certifying close-voting. The resolution's own members stay at the top level
// (so a client of the legacy close-voting response keeps working) with the certification beside them. A passed
// resolution is authority evidence only, never an executed downstream act.
type certifiedResponse struct {
	*domain.BoardResolution
	Certification         *domain.Certification `json:"certification"`
	AuthorityEvidenceOnly bool                  `json:"authority_evidence_only"`
}
