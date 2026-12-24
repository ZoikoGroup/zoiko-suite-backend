package handler

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// Cap-table certification (L20 phase 1). OWNERSHIP_SNAPSHOT_CERTIFY stays the maker step; the checker needs
// CAP_TABLE_CERTIFICATION_APPROVE and revoking needs CAP_TABLE_CERTIFICATION_REVOKE. Both are PROPOSED actions registered
// by access-control migration 000097: until they exist and are granted, authorization-svc denies them (deny by default).
const (
	actionCapTableCertApprove = "CAP_TABLE_CERTIFICATION_APPROVE"
	actionCapTableCertRevoke  = "CAP_TABLE_CERTIFICATION_REVOKE"
)

type CapTableCertificationHandler struct {
	*ShareRegisterHandler
	certs  store.CapTableCertificationStore
	maxAge time.Duration
}

func NewCapTableCertification(base *ShareRegisterHandler, certs store.CapTableCertificationStore) *CapTableCertificationHandler {
	return &CapTableCertificationHandler{ShareRegisterHandler: base, certs: certs}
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
	case errors.Is(err, domain.ErrCertificationNoEvidence), errors.Is(err, domain.ErrCertificationReason):
		writeError(w, http.StatusBadRequest, err.Error())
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
	ctx := store.WithCorrelationID(r.Context(), r.Header.Get("X-Correlation-ID"))
	c, err := h.certs.DecideCertification(ctx, id, principalID, approve, req.Reason)
	if err != nil {
		h.certErr(w, err, "failed to decide the cap table certification")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *CapTableCertificationHandler) Approve(w http.ResponseWriter, r *http.Request) { h.decide(w, r, true) }
func (h *CapTableCertificationHandler) Reject(w http.ResponseWriter, r *http.Request)  { h.decide(w, r, false) }

// Revoke is deliberately NOT behind containment: it only reduces reliance, which is lawful mitigation.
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
	c, err := h.certs.RevokeCertification(ctx, id, principalID, req.Reason)
	if err != nil {
		h.certErr(w, err, "failed to revoke the cap table certification")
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
	res, err := h.certs.CurrentCertification(r.Context(), entityID, asOf, h.maxAge)
	if err != nil {
		h.logger.Error("cap table certification current check failed", zap.Error(err))
		writeCoded(w, http.StatusServiceUnavailable, domain.GateCodeUnavailable, "the certification state could not be determined")
		return
	}
	writeJSON(w, http.StatusOK, res)
}
