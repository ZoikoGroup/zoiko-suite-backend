package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"zoiko.io/evidence-manifest-svc/internal/domain"
	svcmiddleware "zoiko.io/evidence-manifest-svc/internal/middleware"
)

// LegalStore is the persistence the legal evidence manifest kind needs. It is a
// separate interface so the generic Store (and its test doubles) are untouched;
// wire it with Handler.WithLegalStore. Without it the legal routes answer 503.
type LegalStore interface {
	CompleteLegalManifest(ctx context.Context, m *domain.EvidenceManifest, records []domain.ManifestRecord, correlationID string) (*domain.EvidenceManifest, error)
	ListLegalCandidates(ctx context.Context, legalEntityID, subjectType, subjectID string, purpose domain.LegalPurpose, limit int) ([]domain.LegalCandidate, error)
}

// WithLegalStore enables the legal evidence manifest routes.
func (h *Handler) WithLegalStore(ls LegalStore) *Handler {
	h.legal = ls
	return h
}

// maxReadinessCandidates bounds how many sealed manifests of one subject are
// re-verified per readiness call.
const maxReadinessCandidates = 20

// ── POST /v1/legal-evidence-manifests ────────────────────────────────────────

// CreateLegalManifest seals a manifest pushed by a legal service. Order: tenant
// (middleware) → principal → authorization on the body's legal entity → decode
// → validation. EVIDENCE_MANIFEST_GENERATE, as for any manifest.
func (h *Handler) CreateLegalManifest(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if h.legal == nil {
		writeError(w, http.StatusServiceUnavailable, "legal_manifests_unavailable", "")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	var scope struct {
		LegalEntityID string `json:"legal_entity_id"`
	}
	if err := json.Unmarshal(body, &scope); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if scope.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id")
		return
	}
	if !h.authorize(w, r, principalID, scope.LegalEntityID, EvidenceManifestGenerate) {
		return
	}
	var req domain.CreateLegalManifestRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.TenantID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "tenant_id")
		return
	}
	if req.TenantID != svcmiddleware.TenantFromContext(r.Context()) {
		writeError(w, http.StatusForbidden, "tenant_mismatch",
			"tenant_id in the request does not match the verified X-Tenant-Id")
		return
	}
	records, err := domain.BuildLegalRecords(req, principalID, time.Now().UTC())
	if err != nil {
		var inv *domain.LegalInvalidError
		if errors.As(err, &inv) {
			writeError(w, http.StatusBadRequest, "invalid_field", inv.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	st, sid, purpose := req.SubjectType, req.SubjectID, string(req.Purpose)
	manifest := &domain.EvidenceManifest{
		TenantID: req.TenantID, LegalEntityID: req.LegalEntityID, ScenarioType: domain.ScenarioLegalEvidence,
		RequestedBy: principalID, SubjectType: &st, SubjectID: &sid, Purpose: &purpose, AccessExpiresAt: req.AccessExpiresAt,
	}
	// Idempotent replay: with an Idempotency-Key an identical retry returns the
	// stored manifest (200, nothing new sealed, no new event); the same key with
	// a different request is 409. Without a key every call seals a new manifest.
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		if len(key) > 255 {
			writeError(w, http.StatusBadRequest, "invalid_field", "Idempotency-Key: at most 255 characters")
			return
		}
		manifest.IdempotencyKey = key
		manifest.RequestHash = domain.LegalRequestHash(req)
	}
	final, err := h.legal.CompleteLegalManifest(r.Context(), manifest, records, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		if errors.Is(err, domain.ErrIdempotencyKeyConflict) {
			writeError(w, http.StatusConflict, "idempotency_key_conflict",
				"this Idempotency-Key was already used for a different request")
			return
		}
		h.log.Error("CreateLegalManifest: failed to persist manifest", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if final.Replayed {
		writeJSON(w, http.StatusOK, final)
		return
	}
	writeJSON(w, http.StatusCreated, final)
}

// ── GET /v1/legal-evidence-manifests/readiness ───────────────────────────────

// LegalManifestReadiness answers "does this subject have a sealed legal manifest
// that covers what the gate needs?" It is the gate contract for T49 (contract
// certification) and T50 (matter-archive release). Query parameters:
//
//	legal_entity_id          required
//	subject_type, subject_id required (e.g. CONTRACT_VERSION / LEGAL_MATTER)
//	purpose                  ACTION (default) | EXPORT
//	signed_artifact_digest   optional 64-hex SHA-256; when given a signature item
//	                         must carry exactly this digest
//	require_verified         default true; the covering signature must be VERIFIED
//
// ready=false is a block. Reasons are stable codes (domain.Reason*). The seal is
// recomputed from the stored records on every call. Authorization is
// EVIDENCE_MANIFEST_READ on legal_entity_id; the lookup is keyed on that entity,
// so another entity's manifest can never answer for it.
func (h *Handler) LegalManifestReadiness(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if h.legal == nil {
		writeError(w, http.StatusServiceUnavailable, "legal_manifests_unavailable", "")
		return
	}
	qp := r.URL.Query()
	legalEntityID := qp.Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id")
		return
	}
	if !h.authorize(w, r, principalID, legalEntityID, EvidenceManifestRead) {
		return
	}
	q := domain.ReadinessQuery{SubjectType: qp.Get("subject_type"), SubjectID: qp.Get("subject_id"),
		Purpose: domain.PurposeAction, RequireVerified: true}
	if q.SubjectType == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "subject_type")
		return
	}
	if q.SubjectID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "subject_id")
		return
	}
	if p := qp.Get("purpose"); p != "" {
		q.Purpose = domain.LegalPurpose(p)
		if !q.Purpose.Valid() {
			writeError(w, http.StatusBadRequest, "invalid_field", "purpose: must be ACTION or EXPORT")
			return
		}
	}
	if d := qp.Get("signed_artifact_digest"); d != "" {
		d = strings.ToLower(d)
		if len(d) != 64 || strings.Trim(d, "0123456789abcdef") != "" {
			writeError(w, http.StatusBadRequest, "invalid_field", "signed_artifact_digest: must be a 64-character hexadecimal SHA-256 digest")
			return
		}
		q.SignedArtifactDigest = d
	}
	if v := qp.Get("require_verified"); v != "" {
		switch strings.ToLower(v) {
		case "true":
			q.RequireVerified = true
		case "false":
			q.RequireVerified = false
		default:
			writeError(w, http.StatusBadRequest, "invalid_field", "require_verified: must be true or false")
			return
		}
	}
	cands, err := h.legal.ListLegalCandidates(r.Context(), legalEntityID, q.SubjectType, q.SubjectID, q.Purpose, maxReadinessCandidates)
	if err != nil {
		h.log.Error("LegalManifestReadiness: store error", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, domain.EvaluateReadiness(q, cands, time.Now().UTC()))
}
