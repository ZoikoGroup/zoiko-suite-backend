// Package recordchecks puts a corporate record through the checks the services that own the answer can make:
// document-vault-svc for the document it cites, retention-registry-svc for legal holds. It reports what they said.
// A check that cannot be made comes back NOT_CHECKED with the reason; nothing here turns "could not ask" into a pass.
package recordchecks

import (
	"context"
	"errors"
	"strings"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/retention"
	"zoiko.io/corporate-actions-svc/internal/vault"
)

// Vault is what the document check needs from document-vault-svc.
type Vault interface {
	GetVersion(ctx context.Context, caller vault.Caller, versionID string) (*vault.Version, error)
}

// Retention is what the legal-hold check needs from retention-registry-svc.
type Retention interface {
	Resolve(ctx context.Context, caller retention.Caller, recordClass, entityRef string) (*retention.Resolution, error)
}

// Caller is the request the checks are made for.
type Caller struct {
	TenantID      string
	PrincipalID   string
	CorrelationID string
}

// Result is one check's outcome before it is recorded.
type Result struct {
	Kind   string
	Result string
	Reason string
	Detail map[string]interface{}
}

// Checker runs the checks. Either dependency may be nil, which reads as not configured.
type Checker struct {
	vault     Vault
	retention Retention
}

func New(v Vault, r Retention) *Checker { return &Checker{vault: v, retention: r} }

func notChecked(kind, reason string, detail map[string]interface{}) Result {
	return Result{Kind: kind, Result: domain.CheckNotChecked, Reason: reason, Detail: detail}
}

// Document checks the document a record cites. documentRef names a vault document version (see
// vault.VersionIDFromRef); digest is the SHA-256 supplied for it, compared with the content hash the vault stored at
// ingest. The document itself is never read.
func (c *Checker) Document(ctx context.Context, caller Caller, documentRef, digest string) Result {
	versionID, ok := vault.VersionIDFromRef(documentRef)
	if !ok {
		return notChecked(domain.CheckDocument, domain.ReasonNotVaultRef, nil)
	}
	if c == nil || c.vault == nil {
		return notChecked(domain.CheckDocument, domain.ReasonNotConfigured, map[string]interface{}{"vault_version_id": versionID})
	}
	v, err := c.vault.GetVersion(ctx, vault.Caller{TenantID: caller.TenantID, PrincipalID: caller.PrincipalID, CorrelationID: caller.CorrelationID}, versionID)
	detail := map[string]interface{}{"vault_version_id": versionID}
	switch {
	case errors.Is(err, vault.ErrNotConfigured):
		return notChecked(domain.CheckDocument, domain.ReasonNotConfigured, detail)
	case errors.Is(err, vault.ErrNotFound):
		return Result{Kind: domain.CheckDocument, Result: domain.CheckNotFound, Detail: detail}
	case errors.Is(err, vault.ErrAccessDenied):
		return notChecked(domain.CheckDocument, domain.ReasonAccessDenied, detail)
	case err != nil:
		return notChecked(domain.CheckDocument, domain.ReasonUnavailable, detail)
	}
	if v.CommitStatus != "" && !strings.EqualFold(v.CommitStatus, "COMMITTED") {
		detail["vault_commit_status"] = v.CommitStatus
		return notChecked(domain.CheckDocument, domain.ReasonNotCommitted, detail)
	}
	detail["vault_content_hash"] = strings.ToLower(v.ContentHash)
	digest = strings.ToLower(strings.TrimSpace(digest))
	switch {
	case digest == "":
		// The vault holds the version, but nothing was supplied to compare, so nothing is claimed.
		return notChecked(domain.CheckDocument, domain.ReasonNoDigest, detail)
	case digest == strings.ToLower(v.ContentHash):
		detail["digest"] = digest
		return Result{Kind: domain.CheckDocument, Result: domain.CheckVerified, Detail: detail}
	default:
		detail["digest"] = digest
		return Result{Kind: domain.CheckDocument, Result: domain.CheckMismatch, Detail: detail}
	}
}

// LegalHold asks whether an active hold covers corporate records of the legal entity.
func (c *Checker) LegalHold(ctx context.Context, caller Caller, legalEntityID string) Result {
	detail := map[string]interface{}{"record_class": domain.RecordClassCorporateRecord, "entity_ref": legalEntityID}
	if c == nil || c.retention == nil {
		return notChecked(domain.CheckLegalHold, domain.ReasonNotConfigured, detail)
	}
	res, err := c.retention.Resolve(ctx, retention.Caller{TenantID: caller.TenantID, PrincipalID: caller.PrincipalID, CorrelationID: caller.CorrelationID},
		domain.RecordClassCorporateRecord, legalEntityID)
	switch {
	case errors.Is(err, retention.ErrNotConfigured):
		return notChecked(domain.CheckLegalHold, domain.ReasonNotConfigured, detail)
	case errors.Is(err, retention.ErrRefused):
		return notChecked(domain.CheckLegalHold, domain.ReasonRegistryRefused, detail)
	case err != nil:
		return notChecked(domain.CheckLegalHold, domain.ReasonUnavailable, detail)
	}
	if res.Blocked {
		detail["legal_hold_id"], detail["authority"], detail["hold_status"] = res.Hold.ID, res.Hold.Authority, res.Hold.Status
		return Result{Kind: domain.CheckLegalHold, Result: domain.CheckBlocked, Detail: detail}
	}
	return Result{Kind: domain.CheckLegalHold, Result: domain.CheckClear, Detail: detail}
}
