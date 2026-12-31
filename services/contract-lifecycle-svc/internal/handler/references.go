package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/clauses"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/jurisdictions"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/store"
	"zoiko.io/contract-lifecycle-svc/internal/vault"
)

// VaultReader reads one document version from document-vault-svc.
type VaultReader interface {
	Configured() bool
	GetVersion(ctx context.Context, caller vault.Caller, versionID string) (*vault.Version, error)
}

type referenceVerifiers struct {
	templates clauses.TemplateChecker
	vault     VaultReader
}

// WithReferenceChecks wires best-effort validation of the references a contract carries: template_id against
// clause-template-svc and document_vault_id against document-vault-svc (jurisdiction uses WithJurisdictions). A
// reference whose service is not configured or cannot answer is recorded NOT_CHECKED with the reason, never VERIFIED;
// a reference the service answers is not what the contract says is refused with 422.
func (h *Handler) WithReferenceChecks(t clauses.TemplateChecker, v VaultReader) *Handler {
	if c, ok := t.(*clauses.Client); ok && c == nil {
		t = nil
	}
	if c, ok := v.(*vault.Client); ok && c == nil {
		v = nil
	}
	h.refs = &referenceVerifiers{templates: t, vault: v}
	return h
}

func notChecked(kind, value, reason string) domain.ReferenceCheck {
	return domain.ReferenceCheck{Kind: kind, Value: value, Status: domain.RefNotChecked, Reason: reason}
}

// checkTemplateRef verifies template_id. It returns nil when no template is named.
func (h *Handler) checkTemplateRef(ctx context.Context, principalID, templateID string) *domain.ReferenceCheck {
	templateID = strings.TrimSpace(templateID)
	if templateID == "" {
		return nil
	}
	var ck domain.ReferenceCheck
	switch {
	case h.refs == nil || h.refs.templates == nil:
		ck = notChecked(domain.RefTemplate, templateID, "clause-template-svc is not configured (CLAUSE_TEMPLATE_URL)")
	default:
		switch clauses.CheckTemplate(ctx, h.refs.templates, middleware.GetTenantID(ctx), principalID, templateID) {
		case clauses.TemplateFound:
			ck = domain.ReferenceCheck{Kind: domain.RefTemplate, Value: templateID, Status: domain.RefVerified}
		case clauses.TemplateNotFound:
			ck = domain.ReferenceCheck{Kind: domain.RefTemplate, Value: templateID, Status: domain.RefMismatch, Reason: "clause-template-svc has no template with that id"}
		default:
			ck = notChecked(domain.RefTemplate, templateID, "clause-template-svc did not give a usable answer")
		}
	}
	return &ck
}

// checkJurisdictionRef verifies the (already normalised) governing-law code against jurisdiction-rules-svc.
func (h *Handler) checkJurisdictionRef(ctx context.Context, principalID, code string) *domain.ReferenceCheck {
	if code == "" {
		return nil
	}
	var ck domain.ReferenceCheck
	switch h.checkJurisdiction(ctx, principalID, code) {
	case jurisdictions.Verified:
		ck = domain.ReferenceCheck{Kind: domain.RefJurisdiction, Value: code, Status: domain.RefVerified}
	case jurisdictions.Unknown:
		ck = domain.ReferenceCheck{Kind: domain.RefJurisdiction, Value: code, Status: domain.RefMismatch, Reason: "jurisdiction-rules-svc knows no jurisdiction by that code"}
	case jurisdictions.Retired:
		ck = domain.ReferenceCheck{Kind: domain.RefJurisdiction, Value: code, Status: domain.RefMismatch, Reason: "the code resolves to a jurisdiction that has been retired"}
	case jurisdictions.Ambiguous:
		ck = notChecked(domain.RefJurisdiction, code, "more than one jurisdiction answers to that code, so none was chosen")
	default:
		ck = notChecked(domain.RefJurisdiction, code, "jurisdiction-rules-svc is not configured or did not give a usable answer")
	}
	return &ck
}

// checkVaultRef verifies document_vault_id (a document-vault version id) and, when a hash is given, that it is the
// content hash the vault holds for that version. It returns nil when no document is named.
func (h *Handler) checkVaultRef(ctx context.Context, principalID, correlation, vaultID, docHash string) *domain.ReferenceCheck {
	vaultID = strings.TrimSpace(vaultID)
	if vaultID == "" {
		return nil
	}
	ck := func(status, reason string) *domain.ReferenceCheck {
		return &domain.ReferenceCheck{Kind: domain.RefDocumentVault, Value: vaultID, Status: status, Reason: reason}
	}
	if h.refs == nil || h.refs.vault == nil || !h.refs.vault.Configured() {
		return ck(domain.RefNotChecked, "document-vault-svc is not configured (DOCUMENT_VAULT_URL)")
	}
	versionID, ok := vault.VersionIDFromRef(vaultID)
	if !ok {
		return ck(domain.RefNotChecked, "document_vault_id is not a document-vault version reference, so it could not be looked up")
	}
	v, err := h.refs.vault.GetVersion(ctx, vault.Caller{TenantID: middleware.GetTenantID(ctx), PrincipalID: principalID, CorrelationID: correlation}, versionID)
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return ck(domain.RefMismatch, "document-vault-svc holds no such document version for this tenant")
	case errors.Is(err, vault.ErrAccessDenied):
		return ck(domain.RefNotChecked, "document-vault-svc refused the caller, so the document could not be confirmed")
	case err != nil:
		return ck(domain.RefNotChecked, "document-vault-svc is unavailable or did not give a usable answer")
	}
	if docHash != "" {
		held := strings.ToLower(strings.TrimPrefix(strings.ToLower(v.ContentHash), "sha256:"))
		if held != strings.ToLower(docHash) {
			return ck(domain.RefMismatch, "document_hash differs from the content hash document-vault-svc holds for that version")
		}
		return ck(domain.RefVerified, "")
	}
	return ck(domain.RefVerified, "the version exists in the vault; no document_hash was given to compare with its content")
}

// refuseMismatch answers 422 when any check is MISMATCH. It reports whether it did.
func refuseMismatch(w http.ResponseWriter, checks []*domain.ReferenceCheck) bool {
	var bad []domain.ReferenceCheck
	for _, c := range checks {
		if c != nil && c.Status == domain.RefMismatch {
			bad = append(bad, *c)
		}
	}
	if len(bad) == 0 {
		return false
	}
	writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
		"error": domain.ErrReferenceMismatch.Error(), "code": "reference_mismatch", "reference_checks": bad})
	return true
}

func present(checks []*domain.ReferenceCheck) []domain.ReferenceCheck {
	var out []domain.ReferenceCheck
	for _, c := range checks {
		if c != nil {
			out = append(out, *c)
		}
	}
	return out
}

// recordReferenceChecks stores what the checks found against the contract and attaches the current set to c. A
// failure to record is logged and does not undo the write it follows: the contract is already saved, and the checks
// stay readable as NOT_CHECKED (absent) until the next write records them.
func (h *Handler) recordReferenceChecks(ctx context.Context, c *domain.Contract, checks []*domain.ReferenceCheck, a store.Audit) {
	if h.ext == nil || c == nil {
		return
	}
	if rows := present(checks); len(rows) > 0 {
		if err := h.ext.RecordReferenceChecks(ctx, c.ContractID, rows, a); err != nil {
			h.logger.Error("failed to record reference checks", zap.Error(err))
		}
	}
	h.attachReferenceChecks(ctx, c)
}

// attachReferenceChecks sets c.ReferenceChecks to the latest check of each reference kind.
func (h *Handler) attachReferenceChecks(ctx context.Context, c *domain.Contract) {
	if h.ext == nil || c == nil {
		return
	}
	cur, err := h.ext.ListReferenceChecks(ctx, c.ContractID, true)
	if err != nil {
		h.logger.Error("failed to read reference checks", zap.Error(err))
		return
	}
	c.ReferenceChecks = cur
}

// ListReferenceChecks serves GET /v1/contracts/{id}/reference-checks: the current check of each reference kind, or
// with ?history=true every check ever recorded.
func (h *Handler) ListReferenceChecks(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.store.GetContract(r.Context(), id); err != nil {
		h.writeLifecycleErr(w, "failed to get contract", err)
		return
	}
	cur, err := h.ext.ListReferenceChecks(r.Context(), id, r.URL.Query().Get("history") != "true")
	if err != nil {
		h.extErr(w, "failed to list reference checks", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"contract_id": id, "reference_checks": cur, "total": len(cur)})
}
