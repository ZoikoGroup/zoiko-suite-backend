package domain

import (
	"errors"
	"time"
)

// What a corporate record can be checked against, and what each answer means.
const (
	CheckDocument  = "DOCUMENT"   // document-vault-svc
	CheckLegalHold = "LEGAL_HOLD" // retention-registry-svc

	// Results. A check that could not be made is NOT_CHECKED with a reason; it is never a pass.
	CheckVerified   = "VERIFIED"  // the vault holds the document version and its content hash equals the digest supplied
	CheckMismatch   = "MISMATCH"  // the vault holds the document version and its content hash differs from the digest supplied
	CheckNotFound   = "NOT_FOUND" // the vault answered that it holds no such document version
	CheckClear      = "CLEAR"     // retention-registry-svc reports no active hold over corporate records of the entity
	CheckBlocked    = "BLOCKED"   // an active hold covers them
	CheckNotChecked = "NOT_CHECKED"

	// Reasons a check was NOT_CHECKED.
	ReasonNotConfigured   = "NOT_CONFIGURED"        // the service's base URL is not set
	ReasonUnavailable     = "UNAVAILABLE"           // the service did not answer, or answered with something unusable
	ReasonAccessDenied    = "ACCESS_DENIED"         // the service refused the caller
	ReasonNotVaultRef     = "NOT_A_VAULT_REFERENCE" // document_ref does not name a document version in the vault
	ReasonNoDigest        = "NO_DIGEST_TO_COMPARE"  // nothing was supplied to compare with the vault's hash
	ReasonNotCommitted    = "VERSION_NOT_COMMITTED"
	ReasonRegistryRefused = "REGISTRY_REFUSED"
)

// The actions that trigger a check.
const (
	TriggerCreate    = "CREATE"
	TriggerWithdraw  = "WITHDRAW"
	TriggerArchive   = "ARCHIVE"
	TriggerSupersede = "SUPERSEDE"
)

// RecordClassCorporateRecord is the record class document-vault-svc declares for corporate records (its
// records.record_class vocabulary), used to ask retention-registry-svc whether a hold covers them. It is the vault's
// own class, not one invented here.
const RecordClassCorporateRecord = "CORPORATE_RECORD"

// ErrRecordUnderLegalHold means an active legal hold covers corporate records of this legal entity, so the record
// is not withdrawn, archived or superseded until it is released.
var ErrRecordUnderLegalHold = errors.New("an active legal hold covers corporate records of this legal entity")

// ErrDocumentContradicted means document-vault-svc holds the document the record cites and its content hash is not
// the digest supplied, or it holds no such document.
var ErrDocumentContradicted = errors.New("the vault contradicts the document the record cites")

// RecordCheck is one check that was run: what it asked, what the owning service answered, and why when it could not.
type RecordCheck struct {
	CheckID   string                 `json:"check_id"`
	RecordID  string                 `json:"record_id"`
	Kind      string                 `json:"check_kind"`
	Result    string                 `json:"result"`
	Reason    string                 `json:"reason,omitempty"`
	Detail    map[string]interface{} `json:"detail,omitempty"`
	Trigger   string                 `json:"trigger_action"`
	CheckedBy string                 `json:"checked_by"`
	CheckedAt time.Time              `json:"checked_at"`
}
