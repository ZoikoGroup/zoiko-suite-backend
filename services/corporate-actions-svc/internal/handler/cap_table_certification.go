package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// Cap-table certification (L20 phase 1). OWNERSHIP_SNAPSHOT_CERTIFY stays the maker step; the checker needs
// CAP_TABLE_CERTIFICATION_APPROVE and revoking needs CAP_TABLE_CERTIFICATION_REVOKE. Both are PROPOSED actions registered
// by access-control migration 000097: until they exist and are granted, authorization-svc denies them (deny by default).
const (
	actionCapTableCertApprove = "CAP_TABLE_CERTIFICATION_APPROVE"
	actionCapTableCertRevoke  = "CAP_TABLE_CERTIFICATION_REVOKE"
	// PROPOSED by directive 083 E4 (registered by access-control-svc, not here): revoking is maker-checker, so
	// CAP_TABLE_CERTIFICATION_REVOKE proposes, CAP_TABLE_CERTIFICATION_REVOKE_APPROVE approves, and a protective suspension of
	// reliance is its own action.
	actionCapTableCertRevokeApprove = "CAP_TABLE_CERTIFICATION_REVOKE_APPROVE"
	actionCapTableCertSuspend       = "CAP_TABLE_CERTIFICATION_SUSPEND"
)

type CapTableCertificationHandler struct {
	*ShareRegisterHandler
	certs  store.CapTableCertificationStore
	maxAge time.Duration
	checks *recordchecks.Checker
}

func NewCapTableCertification(base *ShareRegisterHandler, certs store.CapTableCertificationStore) *CapTableCertificationHandler {
	return &CapTableCertificationHandler{ShareRegisterHandler: base, certs: certs}
}

// WithChecks sets the vault lookup for the population manifest (Q11, decided 29 Dec 2026). Without it the manifest is
// recorded as UNVERIFIED with reason not_configured.
func (h *CapTableCertificationHandler) WithChecks(c *recordchecks.Checker) *CapTableCertificationHandler {
	h.checks = c
	return h
}

// WithMaxAge sets the maximum age reported by the "current" read (zero: no limit). It must match the gate's.
func (h *CapTableCertificationHandler) WithMaxAge(d time.Duration) *CapTableCertificationHandler {
	h.maxAge = d
	return h
}

func RegisterCapTableCertificationRoutes(r chi.Router, h *CapTableCertificationHandler) {
	r.Route("/v1/cap-table-certifications", func(r chi.Router) {
		r.Post("/", h.Submit)
		r.Get("/", h.List)
		r.Get("/current", h.Current)
		r.Get("/{id}", h.Get)
		r.Get("/{id}/history", h.History)
		r.With(expectVersion).Post("/{id}/approve", h.Approve)
		r.With(expectVersion).Post("/{id}/reject", h.Reject)
		r.With(expectVersion).Post("/{id}/revoke", h.Revoke)
		r.With(expectVersion).Post("/{id}/revoke-approve", h.RevokeApprove)
		r.With(expectVersion).Post("/{id}/suspend", h.Suspend)
	})
}

func writeCoded(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

func (h *CapTableCertificationHandler) certErr(w http.ResponseWriter, err error, what string) {
	switch {
	case errors.Is(err, domain.ErrCertificationNotFound), errors.Is(err, domain.ErrSnapshotNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrCertificationStatus):
		writeCoded(w, http.StatusConflict, "cap_table_certification_status", err.Error())
	case errors.Is(err, domain.ErrCertificationOpen):
		writeCoded(w, http.StatusConflict, "cap_table_certification_open", err.Error())
	case errors.Is(err, domain.ErrCertificationStale):
		writeCoded(w, http.StatusConflict, domain.GateCodeStale, err.Error())
	case errors.Is(err, domain.ErrCertificationChecker):
		writeCoded(w, http.StatusForbidden, "cap_table_certification_checker_not_independent", err.Error())
	case errors.Is(err, domain.ErrCertificationExecutor):
		writeCoded(w, http.StatusForbidden, "cap_table_certification_checker_is_executor", err.Error())
	case errors.Is(err, domain.ErrCertificationNoEvidence), errors.Is(err, domain.ErrCertificationReason),
		errors.Is(err, domain.ErrSuspendEvidenceRequired):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrCertificationEvidenceUnverified):
		writeCoded(w, http.StatusUnprocessableEntity, "evidence_unverified", err.Error())
	case errors.Is(err, domain.ErrCertificationManifestMismatch):
		writeCoded(w, http.StatusUnprocessableEntity, "population_manifest_not_verified", err.Error())
	case errors.Is(err, domain.ErrCertificationManifestRequired):
		writeCoded(w, http.StatusUnprocessableEntity, "population_manifest_required", err.Error())
	case errors.Is(err, domain.ErrCertificationAttestation):
		writeCoded(w, http.StatusUnprocessableEntity, "independent_attestation_required", err.Error())
	case errors.Is(err, domain.ErrRevocationAlreadyRequested):
		writeCoded(w, http.StatusConflict, "cap_table_certification_revocation_already_requested", err.Error())
	case errors.Is(err, domain.ErrRevocationNotRequested):
		writeCoded(w, http.StatusConflict, "cap_table_certification_revocation_not_requested", err.Error())
	case errors.Is(err, domain.ErrRevocationChecker):
		writeCoded(w, http.StatusForbidden, "cap_table_revocation_checker_not_independent", err.Error())
	case errors.Is(err, domain.ErrCertificationEvidence):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.shareErr(w, err, what)
	}
}

// requireExpectedVersion: approve, reject and revoke are decisions on a known state of the certification.
func requireExpectedVersion(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := store.ExpectedVersion(r.Context()); !ok {
		writeError(w, http.StatusBadRequest, "expected_version is required (body member or X-Expected-Version header)")
		return false
	}
	return true
}

func (h *CapTableCertificationHandler) Submit(w http.ResponseWriter, r *http.Request) {
	var req domain.SubmitCertificationRequest
	if !decodeBody(w, r, &req) {
		return
	}
	req.SnapshotID = strings.TrimSpace(req.SnapshotID)
	if req.SnapshotID == "" {
		writeError(w, http.StatusBadRequest, "snapshot_id is required")
		return
	}
	if len(req.EvidenceIDs) == 0 {
		writeError(w, http.StatusBadRequest, domain.ErrCertificationNoEvidence.Error())
		return
	}
	snap, err := h.shares.GetSnapshot(r.Context(), req.SnapshotID)
	if err != nil {
		h.certErr(w, err, "failed to read the ownership snapshot")
		return
	}
	principalID, ok := h.authorize(w, r, snap.LegalEntityID, actionOwnershipSnapshotCert)
	if !ok {
		return
	}
	if h.contained(w, r, snap.LegalEntityID, containment.ClassOwnershipSnapshotCertification) {
		return
	}
	ctx := store.WithCorrelationID(r.Context(), r.Header.Get("X-Correlation-ID"))
	c, err := h.certs.SubmitCertification(ctx, req.SnapshotID, req.EvidenceIDs, principalID)
	if err != nil {
		h.certErr(w, err, "failed to propose the cap table certification")
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (h *CapTableCertificationHandler) decide(w http.ResponseWriter, r *http.Request, approve bool) {
	var req domain.DecideCertificationRequest
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.certs.GetCertification(r.Context(), id)
	if err != nil {
		h.certErr(w, err, "failed to read the cap table certification")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCapTableCertApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if h.contained(w, r, existing.LegalEntityID, containment.ClassOwnershipSnapshotCertification) {
		return
	}
	if !requireExpectedVersion(w, r) {
		return
	}
	if approve && strings.TrimSpace(req.PopulationManifestRef) != "" {
		// Q11: the document vault resolves the manifest. A vault that says the version is not there, or holds a different
		// hash than the digest supplied, refuses the approval; a vault that cannot answer is recorded, never read as a pass.
		res := h.checks.Document(r.Context(), recordchecks.Caller{TenantID: middleware.GetTenantID(r.Context()),
			PrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID")}, req.PopulationManifestRef, req.PopulationManifestDigestSHA256)
		if res.Result == domain.CheckMismatch || res.Result == domain.CheckNotFound {
			h.certErr(w, domain.ErrCertificationManifestMismatch, "")
			return
		}
		look := &domain.ManifestLookup{Check: domain.CheckNotChecked, Reason: res.Reason, Detail: res.Detail}
		if res.Result == domain.CheckVerified {
			look.Check, look.Reason = domain.CheckVerified, ""
		}
		if look.Reason == "" && look.Check != domain.CheckVerified {
			look.Reason = domain.ReasonUnavailable
		}
		req.ManifestLookup = look
	}
	ctx := store.WithCorrelationID(r.Context(), r.Header.Get("X-Correlation-ID"))
	c, err := h.certs.DecideCertification(ctx, id, principalID, approve, req)
	if err != nil {
		h.certErr(w, err, "failed to decide the cap table certification")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *CapTableCertificationHandler) Approve(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, true)
}
func (h *CapTableCertificationHandler) Reject(w http.ResponseWriter, r *http.Request) {
	h.decide(w, r, false)
}

// Revoke is the MAKER step of a permanent revocation (directive 083 E4): it records the request and answers 202; the
// certification keeps its status until a second person approves (RevokeApprove). Deliberately NOT behind containment: it only
// reduces reliance, which is lawful mitigation.
func (h *CapTableCertificationHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	var req domain.RevokeCertificationRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, domain.ErrCertificationReason.Error())
		return
	}
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.certs.GetCertification(r.Context(), id)
	if err != nil {
		h.certErr(w, err, "failed to read the cap table certification")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCapTableCertRevoke); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !requireExpectedVersion(w, r) {
		return
	}
	ctx := store.WithCorrelationID(r.Context(), r.Header.Get("X-Correlation-ID"))
	c, err := h.certs.RequestRevocation(ctx, id, principalID, req.Reason)
	if err != nil {
		h.certErr(w, err, "failed to request the revocation of the cap table certification")
		return
	}
	writeJSON(w, http.StatusAccepted, c)
}

// RevokeApprove is the CHECKER step of a permanent revocation. Not behind containment (it only reduces reliance).
func (h *CapTableCertificationHandler) RevokeApprove(w http.ResponseWriter, r *http.Request) {
	var req domain.ApproveRevocationRequest
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.certs.GetCertification(r.Context(), id)
	if err != nil {
		h.certErr(w, err, "failed to read the cap table certification")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCapTableCertRevokeApprove); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !requireExpectedVersion(w, r) {
		return
	}
	ctx := store.WithCorrelationID(r.Context(), r.Header.Get("X-Correlation-ID"))
	c, err := h.certs.ApproveRevocation(ctx, id, principalID, req.Reason)
	if err != nil {
		h.certErr(w, err, "failed to approve the revocation of the cap table certification")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// Suspend is the immediate protective suspension of reliance (directive 083 E4): an authorised officer, reason and evidence
// reference mandatory, no second person up front but an independent review is required afterwards (the revocation approval,
// by someone other than the suspender). Not behind containment: it only reduces reliance.
func (h *CapTableCertificationHandler) Suspend(w http.ResponseWriter, r *http.Request) {
	var req domain.SuspendCertificationRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" || strings.TrimSpace(req.EvidenceRef) == "" {
		writeError(w, http.StatusBadRequest, domain.ErrSuspendEvidenceRequired.Error())
		return
	}
	id := chi.URLParam(r, "id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	existing, err := h.certs.GetCertification(r.Context(), id)
	if err != nil {
		h.certErr(w, err, "failed to read the cap table certification")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionCapTableCertSuspend); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !requireExpectedVersion(w, r) {
		return
	}
	ctx := store.WithCorrelationID(r.Context(), r.Header.Get("X-Correlation-ID"))
	c, err := h.certs.SuspendCertification(ctx, id, principalID, req)
	if err != nil {
		h.certErr(w, err, "failed to suspend the cap table certification")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *CapTableCertificationHandler) Get(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	c, err := h.certs.GetCertification(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.certErr(w, err, "failed to read the cap table certification")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, actionShareRegisterRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *CapTableCertificationHandler) History(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	c, err := h.certs.GetCertification(r.Context(), id)
	if err != nil {
		h.certErr(w, err, "failed to read the cap table certification")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, actionShareRegisterRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	hist, err := h.certs.CertificationHistory(r.Context(), id)
	if err != nil {
		h.certErr(w, err, "failed to read the certification history")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"history": hist, "total": len(hist)})
}

func (h *CapTableCertificationHandler) List(w http.ResponseWriter, r *http.Request) {
	entityID := r.URL.Query().Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionShareRegisterRead); !ok {
		return
	}
	list, err := h.certs.ListCertifications(r.Context(), entityID)
	if err != nil {
		h.certErr(w, err, "failed to list cap table certifications")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"certifications": list, "total": len(list)})
}

// Current answers "is there a usable certification for this entity and date". It writes nothing (the enforcing gate is the
// one that records a stale finding) and is what other services call.
func (h *CapTableCertificationHandler) Current(w http.ResponseWriter, r *http.Request) {
	entityID := r.URL.Query().Get("legal_entity_id")
	asOf := r.URL.Query().Get("as_of")
	if entityID == "" || asOf == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id and as_of are required")
		return
	}
	if _, err := time.Parse("2006-01-02", asOf); err != nil {
		writeError(w, http.StatusBadRequest, "as_of must be a date (YYYY-MM-DD)")
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionShareRegisterRead); !ok {
		return
	}
	// Directive 083 C7: while containment applies the certification may be inspected (this read answers 200) but is reported
	// unusable: it cannot satisfy a gate. An undeterminable switch state fails closed (503).
	if cerr := containmentUnusable(r.Context(), h.guard, entityID); cerr != nil {
		var ce *containment.ContainedError
		if !errors.As(cerr, &ce) {
			writeCoded(w, http.StatusServiceUnavailable, containment.ErrUnavailable.Code, containment.ErrUnavailable.Msg)
			return
		}
		res, err := h.certs.CurrentCertification(r.Context(), entityID, asOf, h.maxAge)
		if err != nil {
			h.logger.Error("cap table certification current check failed", zap.Error(err))
			writeCoded(w, http.StatusServiceUnavailable, domain.GateCodeUnavailable, "the certification state could not be determined")
			return
		}
		res.Usable = false
		res.ReasonCodes = append([]string{domain.GateCodeContained}, res.ReasonCodes...)
		res.ContainmentScope = ce.Scope
		if res.ContainmentScope == "" {
			res.ContainmentScope = containment.ScopeEntity
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	res, err := h.certs.CurrentCertification(r.Context(), entityID, asOf, h.maxAge)
	if err != nil {
		h.logger.Error("cap table certification current check failed", zap.Error(err))
		writeCoded(w, http.StatusServiceUnavailable, domain.GateCodeUnavailable, "the certification state could not be determined")
		return
	}

	writeJSON(w, http.StatusOK, res)
}

// containmentUnusable answers nil when no switch applies to the entity, a *containment.ContainedError when one does, and any
// other error when the state cannot be determined (nil guard included): default deny.
func containmentUnusable(ctx context.Context, g containment.Guard, legalEntityID string) error {
	if g == nil {
		return containment.ErrUnavailable
	}
	return g.Check(ctx, legalEntityID, containment.ClassOwnershipSnapshotCertification)
}
