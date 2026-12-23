package handler

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/vault"
)

// ZS-LEG-DEC-055 L23 + S1 — import of an externally executed instrument BY SOURCE REFERENCE.
//
// The reference is a document-vault-svc version (vault://<...>/<version id>, or the bare version id): the only form this
// service resolves. The service never fetches a URL: http, https, file and every other scheme are refused, and so is free
// text. Vault access is authorized as the caller (the vault answers for the principal's DOCUMENT_READ), the version is
// immutable, and its content hash must equal the import_source_sha256 the caller states. File upload is not supported.
// scan_status is unchanged: an import stays quarantined and never becomes verified execution.

// actionContractImport is enforced on the import operation (POST /v1/contracts with imported_executed_instrument=true).
const actionContractImport = "CONTRACT_IMPORT"

// Stable codes.
const (
	CodeImportSourceNotVault    = "import_source_not_vault_reference"
	CodeImportHashRequired      = "import_source_hash_required"
	CodeImportFileUnsupported   = "import_file_upload_unsupported"
	CodeImportSourceNotFound    = "import_source_not_found"
	CodeImportSourceDenied      = "import_source_access_denied"
	CodeImportSourceUnavailable = "import_source_unavailable"
	CodeImportHashMismatch      = "import_source_hash_mismatch"
	CodeImportVaultNotConfigured = "import_vault_not_configured"
)

var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
var safeRefRe = regexp.MustCompile(`^[A-Za-z0-9._~/-]+$`)

// parseImportSource validates the reference's FORM only (no network). It returns the vault version id.
func parseImportSource(ref string) (versionID string, err *domain.JurisdictionFieldError) {
	ref = strings.TrimSpace(ref)
	bad := func(why string) (string, *domain.JurisdictionFieldError) {
		return "", &domain.JurisdictionFieldError{Code: CodeImportSourceNotVault,
			Message: "import_source_reference must be a document-vault version reference (vault://<...>/<version id> or the bare version id): " + why + "; arbitrary URLs and free text are not accepted and are never fetched"}
	}
	if strings.Contains(ref, "://") {
		rest, ok := strings.CutPrefix(ref, "vault://")
		if !ok || strings.Contains(rest, "://") || !safeRefRe.MatchString(rest) || strings.Contains(rest, "..") {
			return bad("the scheme is not vault")
		}
	}
	id, ok := vault.VersionIDFromRef(ref)
	if !ok {
		return bad("it does not name a vault document version")
	}
	return id, nil
}

// importSourceFromCreate validates the import inputs of a create request that need no I/O.
func importSourceFromCreate(req *domain.CreateContractRequest) *domain.JurisdictionFieldError {
	if len(req.ImportFile) > 0 {
		return &domain.JurisdictionFieldError{Code: CodeImportFileUnsupported,
			Message: "importing an uploaded file is not supported; upload the instrument to the document vault and import it by reference (import_source_reference + import_source_sha256)"}
	}
	if !req.ImportedExecutedInstrument {
		if strings.TrimSpace(req.ImportSourceSHA256) != "" {
			return &domain.JurisdictionFieldError{Code: "import_source_reference_required", Message: "import_source_sha256 is only valid with imported_executed_instrument"}
		}
		return nil
	}
	if strings.TrimSpace(req.ImportSourceReference) == "" {
		return nil // the existing import_source_reference_required refusal follows
	}
	if _, err := parseImportSource(req.ImportSourceReference); err != nil {
		return err
	}
	req.ImportSourceSHA256 = strings.ToLower(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(req.ImportSourceSHA256)), "sha256:"))
	if !sha256HexRe.MatchString(req.ImportSourceSHA256) {
		return &domain.JurisdictionFieldError{Code: CodeImportHashRequired,
			Message: "import_source_sha256 (64 hex characters) is required: the content hash is verified against the immutable vault version"}
	}
	return nil
}

// verifyImportSource authorizes Vault access as the caller and compares the immutable version's content hash. It writes
// the refusal and returns false when the import cannot proceed (fail closed: an unconfigured or unavailable vault refuses).
func (h *Handler) verifyImportSource(w http.ResponseWriter, r *http.Request, principalID string, req *domain.CreateContractRequest) bool {
	versionID, _ := parseImportSource(req.ImportSourceReference)
	if h.refs == nil || h.refs.vault == nil || !h.refs.vault.Configured() {
		writeCoded(w, http.StatusServiceUnavailable, CodeImportVaultNotConfigured,
			"document-vault-svc is not configured (DOCUMENT_VAULT_URL), so the import source cannot be verified and the import is refused")
		return false
	}
	v, err := h.refs.vault.GetVersion(r.Context(), vault.Caller{TenantID: middleware.GetTenantID(r.Context()), PrincipalID: principalID,
		CorrelationID: r.Header.Get("X-Correlation-ID")}, versionID)
	switch {
	case errors.Is(err, vault.ErrNotFound):
		writeCoded(w, http.StatusUnprocessableEntity, CodeImportSourceNotFound, "document-vault-svc holds no such document version for this tenant")
		return false
	case errors.Is(err, vault.ErrAccessDenied):
		writeCoded(w, http.StatusForbidden, CodeImportSourceDenied, "document-vault-svc refused the caller access to the import source")
		return false
	case err != nil:
		writeCoded(w, http.StatusServiceUnavailable, CodeImportSourceUnavailable, "document-vault-svc is unavailable, so the import source cannot be verified")
		return false
	}
	if v.CommitStatus != "" && v.CommitStatus != "COMMITTED" {
		writeCoded(w, http.StatusUnprocessableEntity, CodeImportSourceNotFound, "the vault version is not COMMITTED")
		return false
	}
	held := strings.ToLower(strings.TrimPrefix(strings.ToLower(v.ContentHash), "sha256:"))
	if held != req.ImportSourceSHA256 {
		writeCoded(w, http.StatusUnprocessableEntity, CodeImportHashMismatch, "import_source_sha256 differs from the content hash the vault holds for that immutable version")
		return false
	}
	return true
}
