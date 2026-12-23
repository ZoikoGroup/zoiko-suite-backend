package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/evidencemanifest"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// WithEvidenceManifest wires the legal evidence manifest gates (LEG-CTRL-034 / 039; T49, T50). Round 2 Q13: the
// evidence_manifest check always blocks contract execution (requireContract is kept for callers but ignored; it was the
// CONTRACT_REQUIRE_EVIDENCE_MANIFEST=false bypass). requireMatter makes it block archiving a matter; when false that check is
// advisory (archiving is not one of the gated commands). With a nil checker the check reports NOT_CONFIGURED, which
// blocks where it is required (fail closed).
func (h *Handler) WithEvidenceManifest(c evidencemanifest.Checker, _ bool, requireMatter bool) *Handler {
	// A typed-nil *Client must read as "not configured", not as a client that errors.
	if cl, ok := c.(*evidencemanifest.Client); ok && cl == nil {
		c = nil
	}
	h.manifest = c
	h.manifestRequiredContract = true
	h.manifestRequiredMatter = requireMatter
	return h
}

// manifestCheck turns one readiness answer into a gate check. required decides whether it blocks.
func (h *Handler) manifestCheck(ctx context.Context, q evidencemanifest.Query, required bool) domain.ExecutionCheck {
	ck := domain.ExecutionCheck{Code: domain.CheckEvidenceManifest, Advisory: !required}
	if h.manifest == nil {
		ck.Status, ck.Detail = domain.CheckNotConfigured, "evidence-manifest-svc is not configured (EVIDENCE_MANIFEST_URL), so the sealed evidence manifest could not be confirmed"
		return ck
	}
	q.TenantID = middleware.GetTenantID(ctx)
	// A signature must be VERIFIED only when the gate is enforcing; an advisory read reports the full picture.
	q.RequireVerified = true
	res, err := h.manifest.Readiness(ctx, q)
	if err != nil {
		if errors.Is(err, evidencemanifest.ErrUnavailable) {
			ck.Status, ck.Detail = domain.CheckUnavailable, "evidence-manifest-svc could not be reached or did not answer, so the sealed evidence manifest could not be confirmed"
		} else {
			ck.Status, ck.Detail = domain.CheckUnavailable, "the evidence manifest could not be confirmed"
		}
		return ck
	}
	if !res.Ready {
		ck.Status = domain.CheckBlocked
		ck.Reasons = res.Reasons
		ck.Detail = fmt.Sprintf("no sealed evidence manifest covers this %s (%s)", strings.ToLower(strings.ReplaceAll(q.SubjectType, "_", " ")), strings.Join(res.Reasons, ", "))
		return ck
	}
	ck.Status = domain.CheckPass
	return ck
}

// contractManifestCheck is the T49 check: a sealed manifest for the contract must cover the signed artifact digest.
// The digest is the one the caller presents, else the executed document hash, else the one sealed at approval.
func (h *Handler) contractManifestCheck(ctx context.Context, c *domain.Contract, in gateInput) domain.ExecutionCheck {
	digest := strings.ToLower(in.DocumentHash)
	if digest == "" && c.DocumentHash != nil {
		digest = strings.ToLower(*c.DocumentHash)
	}
	if digest == "" && h.ext != nil {
		if art, err := h.ext.GetApprovedDigest(ctx, c.ContractID); err == nil {
			digest = strings.ToLower(art)
		}
	}
	return h.manifestCheck(ctx, evidencemanifest.Query{
		PrincipalID:          in.Principal,
		CorrelationID:        in.Correlation,
		LegalEntityID:        c.LegalEntityID,
		SubjectType:          evidencemanifest.SubjectContractVersion,
		SubjectID:            c.ContractID,
		Purpose:              evidencemanifest.PurposeAction,
		SignedArtifactDigest: digest,
	}, h.manifestRequiredContract)
}

// matterArchiveReadiness is the T50 check: archiving releases the matter's archive, so a sealed EXPORT manifest with
// source digests and an unexpired access expiry must exist.
func (h *Handler) matterArchiveReadiness(ctx context.Context, m *domain.Matter, principalID, correlation string) *domain.ArchiveReadiness {
	ck := h.manifestCheck(ctx, evidencemanifest.Query{
		PrincipalID:   principalID,
		CorrelationID: correlation,
		LegalEntityID: m.LegalEntityID,
		SubjectType:   evidencemanifest.SubjectLegalMatter,
		SubjectID:     m.MatterID,
		Purpose:       evidencemanifest.PurposeExport,
	}, h.manifestRequiredMatter)
	out := &domain.ArchiveReadiness{MatterID: m.MatterID, Checks: []domain.ExecutionCheck{ck}, Ready: ck.Status == domain.CheckPass || ck.Advisory}
	return out
}
