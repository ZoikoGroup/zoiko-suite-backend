package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/board-resolutions-svc/internal/containment"
	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/evidencereq"
)

// Permissions added by Q10 on the resolution side. Snapshot preparation reuses RESOLUTION_ROSTER_SYNC, opening
// reuses RESOLUTION_OPEN_VOTING, ballots and conflicts reuse RESOLUTION_VOTE, certification reuses
// RESOLUTION_CLOSE_VOTING.
const (
	actionResolutionProxyRecord   = "RESOLUTION_PROXY_RECORD"
	actionResolutionProxyVerify   = "RESOLUTION_PROXY_VERIFY"
	actionResolutionProxyRevoke   = "RESOLUTION_PROXY_REVOKE"
	actionResolutionRestartVoting = "RESOLUTION_RESTART_VOTING"
	actionExternalAdoptionRecord  = "RESOLUTION_EXTERNAL_ADOPTION_RECORD"
	actionExternalAdoptionVerify  = "RESOLUTION_EXTERNAL_ADOPTION_VERIFY"
)

func registerPolicyVotingRoutes(r chi.Router, h *Handler) {
	r.Post("/{id}/entitlement-snapshots", h.CreateEntitlementSnapshot)
	r.Get("/{id}/entitlement-snapshots", h.ListEntitlementSnapshots)
	r.Get("/{id}/entitlement-snapshots/{snapshotId}", h.GetEntitlementSnapshot)
	r.Get("/{id}/entitlement-snapshots/{snapshotId}/preview", h.PreviewEntitlementSnapshot)
	r.Post("/{id}/proxy-delegations", h.RecordProxyDelegation)
	r.Get("/{id}/proxy-delegations", h.ListProxyDelegations)
	r.Post("/{id}/proxy-delegations/{delegationId}/verify", h.VerifyProxyDelegation)
	r.Post("/{id}/proxy-delegations/{delegationId}/revoke", h.RevokeProxyDelegation)
	r.Post("/{id}/entitlement-conflicts", h.DeclareEntitlementConflict)
	r.Get("/{id}/entitlement-conflicts", h.ListEntitlementConflicts)
	r.Get("/{id}/ballots", h.ListBallots)
	r.Get("/{id}/tally", h.GetPolicyTally)
	r.Get("/{id}/certification", h.GetCertification)
	r.Post("/{id}/restart-voting", h.RestartVoting)
	r.Post("/{id}/external-adoption", h.RecordExternalAdoption)
	r.Get("/{id}/external-adoption", h.GetExternalAdoption)
	r.Post("/{id}/external-adoption/verify", h.VerifyExternalAdoption)
}

// readOnly resolves the caller and checks the resolution exists, for plain reads.
func (h *Handler) readOnly(w http.ResponseWriter, r *http.Request) (string, bool) {
	if _, _, ok := h.base(w, r); !ok {
		return "", false
	}
	return chi.URLParam(r, "id"), true
}

func (h *Handler) CreateEntitlementSnapshot(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionRosterSync)
	if !ok {
		return
	}
	var req domain.CreateEntitlementSnapshotRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	h.stage(r.Context(), "resolution.entitlement_snapshot_created", id, tenantID, existing.LegalEntityID, principalID,
		r.Header.Get("X-Correlation-ID"), func(v any) (any, bool) {
			sn := v.(*domain.EntitlementSnapshot)
			return map[string]interface{}{
				"resolution_id": id, "snapshot_id": sn.SnapshotID, "record_date": sn.RecordDate, "register_basis": sn.RegisterBasis,
				"source_register_version": sn.SourceRegisterVersion, "entitlement_hash": sn.EntitlementHash,
				"entitlement_count": len(sn.Entitlements),
			}, true
		})
	sn, err := h.store.CreateEntitlementSnapshot(r.Context(), id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to create entitlement snapshot", err)
		return
	}
	h.settle(r.Context(), sn)
	writeJSON(w, http.StatusCreated, sn)
}

func (h *Handler) ListEntitlementSnapshots(w http.ResponseWriter, r *http.Request) {
	id, _, _, _, ok := h.loadAndAuthorize(w, r, actionResolutionRosterSync)
	if !ok {
		return
	}
	sns, err := h.store.ListEntitlementSnapshots(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to list entitlement snapshots", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"snapshots": sns})
}

func (h *Handler) GetEntitlementSnapshot(w http.ResponseWriter, r *http.Request) {
	id, _, _, _, ok := h.loadAndAuthorize(w, r, actionResolutionRosterSync)
	if !ok {
		return
	}
	sn, err := h.store.GetEntitlementSnapshot(r.Context(), id, chi.URLParam(r, "snapshotId"))
	if err != nil {
		h.writeStoreErr(w, "failed to get entitlement snapshot", err)
		return
	}
	writeJSON(w, http.StatusOK, sn)
}

// PreviewEntitlementSnapshot is the roster preview. It needs no approved policy and never opens anything; it says
// what would block opening.
func (h *Handler) PreviewEntitlementSnapshot(w http.ResponseWriter, r *http.Request) {
	id, _, _, _, ok := h.loadAndAuthorize(w, r, actionResolutionRosterSync)
	if !ok {
		return
	}
	pv, err := h.store.PreviewEntitlementSnapshot(r.Context(), id, chi.URLParam(r, "snapshotId"), r.URL.Query().Get("policy_id"))
	if err != nil {
		h.writeStoreErr(w, "failed to preview entitlement snapshot", err)
		return
	}
	writeJSON(w, http.StatusOK, pv)
}

func (h *Handler) RecordProxyDelegation(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionProxyRecord)
	if !ok {
		return
	}
	var req domain.RecordProxyDelegationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	h.stage(r.Context(), "resolution.proxy_recorded", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	p, err := h.store.RecordProxyDelegation(r.Context(), id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to record proxy delegation", err)
		return
	}
	h.settle(r.Context(), p)
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handler) VerifyProxyDelegation(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionProxyVerify)
	if !ok {
		return
	}
	h.stage(r.Context(), "resolution.proxy_verified", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	p, err := h.store.VerifyProxyDelegation(r.Context(), id, chi.URLParam(r, "delegationId"), principalID)
	if err != nil {
		h.writeStoreErr(w, "failed to verify proxy delegation", err)
		return
	}
	h.settle(r.Context(), p)
	writeJSON(w, http.StatusOK, p)
}

// RevokeProxyDelegation revokes a proxy delegation from now on (RESOLUTION_PROXY_REVOKE). A reason is required. A ballot
// already cast under the delegation is kept; the delegation cannot be used for any later vote.
//
//	200 -> the delegation, now carrying revoked_at / revoked_by / revocation_reason
//	422 -> reason missing
//	404 -> no such delegation
//	409 -> already revoked, or the resolution is no longer open to proxy changes
func (h *Handler) RevokeProxyDelegation(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionProxyRevoke)
	if !ok {
		return
	}
	var req domain.RevokeProxyDelegationRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		h.writeStoreErr(w, "failed to revoke proxy delegation", err)
		return
	}
	h.stage(r.Context(), "resolution.proxy_revoked", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	p, err := h.store.RevokeProxyDelegation(r.Context(), id, chi.URLParam(r, "delegationId"), principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to revoke proxy delegation", err)
		return
	}
	h.settle(r.Context(), p)
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) ListProxyDelegations(w http.ResponseWriter, r *http.Request) {
	id, ok := h.readOnly(w, r)
	if !ok {
		return
	}
	ps, err := h.store.ListProxyDelegations(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to list proxy delegations", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"proxy_delegations": ps})
}

// DeclareEntitlementConflict records a conflict against an entitlement. The caller's own is self-declared; anyone
// else must cite evidence. It is preserved either way; the policy decides what a conflict does to the tally.
func (h *Handler) DeclareEntitlementConflict(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionVote)
	if !ok {
		return
	}
	var req domain.DeclareEntitlementConflictRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	h.stage(r.Context(), "resolution.entitlement_conflict_declared", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	c, err := h.store.DeclareEntitlementConflict(r.Context(), id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to record entitlement conflict", err)
		return
	}
	h.settle(r.Context(), c)
	writeJSON(w, http.StatusCreated, c)
}

func (h *Handler) ListEntitlementConflicts(w http.ResponseWriter, r *http.Request) {
	id, ok := h.readOnly(w, r)
	if !ok {
		return
	}
	cs, err := h.store.ListEntitlementConflicts(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to list entitlement conflicts", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"conflicts": cs})
}

func (h *Handler) ListBallots(w http.ResponseWriter, r *http.Request) {
	id, ok := h.readOnly(w, r)
	if !ok {
		return
	}
	led, err := h.store.ListBallots(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to list ballots", err)
		return
	}
	writeJSON(w, http.StatusOK, led)
}

// GetPolicyTally is the live tally under the policy frozen at opening. It is authoritative only once certified.
func (h *Handler) GetPolicyTally(w http.ResponseWriter, r *http.Request) {
	id, ok := h.readOnly(w, r)
	if !ok {
		return
	}
	t, err := h.store.PolicyTally(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to compute tally", err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *Handler) GetCertification(w http.ResponseWriter, r *http.Request) {
	id, ok := h.readOnly(w, r)
	if !ok {
		return
	}
	c, err := h.store.GetCertification(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get certification", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// RestartVoting is the controlled restart after a material change (text, policy, population, binding).
func (h *Handler) RestartVoting(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionResolutionRestartVoting)
	if !ok {
		return
	}
	if h.contained(w, r, existing.LegalEntityID, containment.ClassVotingInitiation) {
		return
	}
	var req domain.RestartVotingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	h.stage(ctx, "resolution.voting_restarted", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), func(v any) (any, bool) { return v.([]any)[1], true })
	res, rs, err := h.store.RestartVoting(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to restart voting", err)
		return
	}
	h.settle(ctx, []any{res, rs})
	writeJSON(w, http.StatusOK, map[string]interface{}{"resolution": res, "restart": rs})
}

func (h *Handler) RecordExternalAdoption(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionExternalAdoptionRecord)
	if !ok {
		return
	}
	var req domain.RecordExternalAdoptionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx, ok := expectedVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	h.stage(ctx, "resolution.external_adoption_recorded", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), nil)
	a, err := h.store.RecordExternalAdoption(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to record external adoption", err)
		return
	}
	h.settle(ctx, a)
	writeJSON(w, http.StatusCreated, a)
}

// VerifyExternalAdoption is the independent verification of the evidence that the decision was adopted outside this
// service. On success the resolution is ADOPTED_EXTERNAL: authority evidence, with no digital vote simulated.
func (h *Handler) VerifyExternalAdoption(w http.ResponseWriter, r *http.Request) {
	id, principalID, tenantID, existing, ok := h.loadAndAuthorize(w, r, actionExternalAdoptionVerify)
	if !ok {
		return
	}
	var req domain.VerifyExternalAdoptionRequest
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
	// Verifying an external adoption establishes the decision (ADOPTED_EXTERNAL), the same kind of act as certifying a
	// vote, so a RESOLUTION_CERTIFICATION containment switch stops it too (L20).
	if h.contained(w, r, existing.LegalEntityID, containment.ClassResolutionCertification) {
		return
	}
	if existing.CreatedBy == principalID {
		writeSelfApprovalRefused(w)
		return
	}
	arts := []evidencereq.Artifact{{EvidenceType: "SUPPORTING_DOCUMENT", ReferenceID: req.VerificationEvidenceRef}}
	if !h.gateEvidence(w, r, tenantID, existing.LegalEntityID, string(existing.Category), actionExternalAdoptionVerify, principalID, arts) {
		return
	}
	h.stage(ctx, "resolution.external_adoption_verified", id, tenantID, existing.LegalEntityID, principalID, r.Header.Get("X-Correlation-ID"), func(v any) (any, bool) { return v.([]any)[1], true })
	res, a, err := h.store.VerifyExternalAdoption(ctx, id, principalID, req)
	if err != nil {
		h.writeStoreErr(w, "failed to verify external adoption", err)
		return
	}
	h.settle(ctx, []any{res, a})
	writeJSON(w, http.StatusOK, map[string]interface{}{"resolution": res, "external_adoption": a, "authority_evidence_only": true})
}

func (h *Handler) GetExternalAdoption(w http.ResponseWriter, r *http.Request) {
	id, ok := h.readOnly(w, r)
	if !ok {
		return
	}
	a, err := h.store.GetExternalAdoption(r.Context(), id)
	if err != nil {
		h.writeStoreErr(w, "failed to get external adoption", err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}
