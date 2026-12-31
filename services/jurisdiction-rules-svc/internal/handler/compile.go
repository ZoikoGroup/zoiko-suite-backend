package handler

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/jurisdiction-rules-svc/internal/domain"
	"zoiko.io/jurisdiction-rules-svc/internal/events"
	"zoiko.io/jurisdiction-rules-svc/internal/store"
)

// ZS-JUR-001 Wave 1: compile, sign, verify and the trusted-key registry.
// Compile, sign, verify and key administration are separate authorization
// actions: authoring, signing and promotion are separate privileged
// capabilities (s28).

// WithSigner supplies the signer used by the sign command. Without one the
// sign command fails closed with 503 signing_not_configured.
func (h *Handler) WithSigner(s domain.Signer) *Handler {
	h.signer = s
	return h
}

func registerCompileRoutes(r chi.Router, h *Handler) {
	r.Get("/v1/packs/{pack_ref}/versions/{version}/artifact", h.GetPackArtifact)
	r.Post("/v1/packs/{pack_ref}/versions/{version}/verify", h.VerifyPackArtifact)
	r.Get("/v1/pack-signing-keys", h.ListSigningKeys)

	r.Post("/v1/admin/packs/{pack_ref}/versions/{version}/compile", h.CompilePackVersion)
	r.Post("/v1/admin/packs/{pack_ref}/versions/{version}/sign", h.SignPackVersion)
	r.Post("/v1/admin/pack-signing-keys", h.RegisterSigningKey)
	r.Post("/v1/admin/pack-signing-keys/{key_ref}/retire", h.RetireSigningKey)
	r.Post("/v1/admin/pack-signing-keys/{key_ref}/revoke", h.RevokeSigningKey)
}

func (h *Handler) writeCompileError(w http.ResponseWriter, r *http.Request, err error, corr string) {
	var cf *store.CompileFailure
	switch {
	case errors.As(err, &cf):
		writeProblemWith(w, r, http.StatusUnprocessableEntity, "compile_failed",
			"the pack has errors and no artifact was produced", map[string]any{"report": cf.Report})
	case errors.Is(err, domain.ErrObligationInvalid):
		// A schema-v2 deadline rule cannot be compiled yet (ADR-0001): refused, not retryable.
		writeError(w, r, http.StatusUnprocessableEntity, "unsupported_deadline_schema", err.Error())
	case errors.Is(err, domain.ErrNotUnderReview):
		writeError(w, r, http.StatusConflict, "not_under_review", err.Error())
	case errors.Is(err, domain.ErrAlreadyCompiled):
		writeError(w, r, http.StatusConflict, "already_compiled", err.Error())
	case errors.Is(err, domain.ErrNotCompiled):
		writeError(w, r, http.StatusNotFound, "not_compiled", err.Error())
	case errors.Is(err, domain.ErrKeyNotFound):
		writeError(w, r, http.StatusNotFound, "signing_key_not_found", err.Error())
	case errors.Is(err, domain.ErrKeyMismatch):
		writeError(w, r, http.StatusConflict, "key_mismatch", err.Error())
	case errors.Is(err, domain.ErrSigningNotConfigured):
		writeError(w, r, http.StatusServiceUnavailable, "signing_not_configured", err.Error())
	case errors.Is(err, domain.ErrSigningKeyNotActive):
		writeError(w, r, http.StatusServiceUnavailable, "signing_key_not_active", err.Error())
	default:
		h.writeRegistryError(w, r, err, corr)
	}
}

// CompilePackVersion compiles a REVIEW version into an unsigned artifact.
// 201 new artifact, 200 identical replay, 422 compile errors (report in body).
func (h *Handler) CompilePackVersion(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.admin(w, r, "jurisdiction_pack_version", "compile")
	if !ok {
		return
	}
	a, created, err := h.registry.CompilePackVersion(r.Context(), chi.URLParam(r, "pack_ref"), chi.URLParam(r, "version"), actor)
	if err != nil {
		h.writeCompileError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	if created {
		h.emitRegistry(r, events.EventPackVersionCompiled, a.PackVersionID, actor, map[string]any{
			"pack_version_id": a.PackVersionID, "pack_ref": a.PackRef, "version": a.Version, "artifact_digest": a.ArtifactDigest,
			"warnings": a.Report.Warnings})
		writeJSON(w, http.StatusCreated, a)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// SignPackVersion signs the compiled artifact with the service's signing key.
func (h *Handler) SignPackVersion(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.admin(w, r, "jurisdiction_pack_version", "sign")
	if !ok {
		return
	}
	if h.signer == nil {
		h.writeCompileError(w, r, domain.ErrSigningNotConfigured, "")
		return
	}
	a, changed, err := h.registry.SignPackVersion(r.Context(), chi.URLParam(r, "pack_ref"), chi.URLParam(r, "version"), h.signer, actor)
	if err != nil {
		h.writeCompileError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	if changed {
		h.emitRegistry(r, events.EventPackVersionSigned, a.PackVersionID, actor, map[string]any{
			"pack_version_id": a.PackVersionID, "pack_ref": a.PackRef, "version": a.Version,
			"artifact_digest": a.ArtifactDigest, "signature_key_ref": a.SignatureKeyRef})
	}
	writeJSON(w, http.StatusOK, a)
}

// GetPackArtifact returns the artifact and its live verification verdict.
func (h *Handler) GetPackArtifact(w http.ResponseWriter, r *http.Request) {
	a, res, err := h.registry.VerifyPackArtifact(r.Context(), chi.URLParam(r, "pack_ref"), chi.URLParam(r, "version"))
	if err != nil {
		h.writeCompileError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifact": a, "verification": res})
}

// VerifyPackArtifact is the loader-facing check (JUR-NEG-03, JUR-NEG-04).
// It answers 200 only when the artifact is verified and 409 otherwise, so a
// caller that ignores the body still fails closed. A failure also emits a
// security event.
func (h *Handler) VerifyPackArtifact(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.admin(w, r, "jurisdiction_pack_version", "verify")
	if !ok {
		return
	}
	ref, version := chi.URLParam(r, "pack_ref"), chi.URLParam(r, "version")
	a, res, err := h.registry.VerifyPackArtifact(r.Context(), ref, version)
	if err != nil {
		// A pack version with no artifact is itself unverifiable: fail closed.
		if errors.Is(err, domain.ErrNotCompiled) {
			h.emitRegistry(r, events.EventPackVerificationFailed, ref+"@"+version, actor, map[string]any{
				"pack_ref": ref, "version": version, "reasons": []string{domain.ReasonUnsigned, "not_compiled"}})
			writeProblemWith(w, r, http.StatusConflict, "artifact_unverified", "the pack version has no compiled artifact",
				map[string]any{"verified": false, "reasons": []string{"not_compiled"}})
			return
		}
		h.writeCompileError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	if !res.Verified {
		h.emitRegistry(r, events.EventPackVerificationFailed, a.PackVersionID, actor, map[string]any{
			"pack_version_id": a.PackVersionID, "pack_ref": ref, "version": version, "reasons": res.Reasons})
		// The verification result stays on the problem as extension members.
		extra := map[string]any{}
		raw, _ := json.Marshal(res)
		_ = json.Unmarshal(raw, &extra)
		writeProblemWith(w, r, http.StatusConflict, "artifact_unverified", "the pack artifact failed verification", extra)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// ── trusted signing keys ────────────────────────────────────────────────────

type RegisterSigningKeyRequest struct {
	KeyRef    string `json:"key_ref"`
	Algorithm string `json:"algorithm"`
	PublicKey string `json:"public_key"` // base64
}

// RegisterSigningKey registers a PUBLIC key. A private key is never accepted.
func (h *Handler) RegisterSigningKey(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.admin(w, r, "pack_signing_key", "register")
	if !ok {
		return
	}
	var req RegisterSigningKeyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if field := firstBlank(requiredField{"key_ref", req.KeyRef}, requiredField{"public_key", req.PublicKey}); field != "" {
		writeMissingField(w, r, field)
		return
	}
	alg := strings.ToUpper(strings.TrimSpace(req.Algorithm))
	if alg == "" {
		alg = domain.AlgorithmEd25519
	}
	if alg != domain.AlgorithmEd25519 {
		writeError(w, r, http.StatusBadRequest, "unsupported_algorithm", "only ED25519 is supported")
		return
	}
	pub, err := base64.StdEncoding.DecodeString(req.PublicKey)
	if err != nil || len(pub) != 32 {
		writeError(w, r, http.StatusBadRequest, "invalid_public_key", "public_key must be a base64 32-byte Ed25519 public key")
		return
	}
	if !keyRefRe.MatchString(req.KeyRef) {
		writeError(w, r, http.StatusBadRequest, "invalid_key_ref", "key_ref must be lowercase letters, digits and . _ : -")
		return
	}
	k, created, err := h.registry.RegisterSigningKey(r.Context(), req.KeyRef, alg, pub, actor)
	if err != nil {
		h.writeCompileError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	if created {
		h.emitRegistry(r, events.EventSigningKeyRegistered, k.KeyRef, actor, map[string]any{"key_ref": k.KeyRef, "algorithm": k.Algorithm})
		writeJSON(w, http.StatusCreated, k)
		return
	}
	writeJSON(w, http.StatusOK, k)
}

func (h *Handler) ListSigningKeys(w http.ResponseWriter, r *http.Request) {
	p, ok := h.beginList(w, r, nil, nil)
	if !ok {
		return
	}
	ks, err := h.registry.ListSigningKeys(r.Context())
	if err != nil {
		h.writeCompileError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	finishListAs(h, w, r, p, "keys", pageOf(p, ks))
}

type KeyStatusRequest struct {
	Reason string `json:"reason"`
}

func (h *Handler) RetireSigningKey(w http.ResponseWriter, r *http.Request) {
	h.setKeyStatus(w, r, "retire", domain.KeyRetired, events.EventSigningKeyRetired)
}

func (h *Handler) RevokeSigningKey(w http.ResponseWriter, r *http.Request) {
	h.setKeyStatus(w, r, "revoke", domain.KeyRevoked, events.EventSigningKeyRevoked)
}

func (h *Handler) setKeyStatus(w http.ResponseWriter, r *http.Request, action, status, event string) {
	actor, ok := h.admin(w, r, "pack_signing_key", action)
	if !ok {
		return
	}
	var req KeyStatusRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeMissingField(w, r, "reason")
		return
	}
	k, changed, err := h.registry.SetSigningKeyStatus(r.Context(), chi.URLParam(r, "key_ref"), status, req.Reason, actor)
	if err != nil {
		h.writeCompileError(w, r, err, r.Header.Get("X-Correlation-ID"))
		return
	}
	if changed {
		h.emitRegistry(r, event, k.KeyRef, actor, map[string]any{"key_ref": k.KeyRef, "status": k.Status, "reason": req.Reason})
	}
	writeJSON(w, http.StatusOK, k)
}
