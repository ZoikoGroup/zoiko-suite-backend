package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Cap-table certification (directive item L20). A certification is the independent CHECKER step over an ownership snapshot
// that OWNERSHIP_SNAPSHOT_CERTIFY froze. It covers ledger consistency only; the scope statement and the not-certified list
// are returned on every read.

type CertificationStatus string

const (
	CertProposed  CertificationStatus = "PROPOSED"
	CertCertified CertificationStatus = "CERTIFIED"
	// CertSuspended is a protective suspension of reliance (directive 083 E4). It is never reinstated: only a new,
	// independent certification restores reliance, or a second person approves the revocation.
	CertSuspended   CertificationStatus = "SUSPENDED"
	CertRejected    CertificationStatus = "REJECTED"
	CertInvalidated CertificationStatus = "INVALIDATED"
	CertRevoked     CertificationStatus = "REVOKED"
	CertSuperseded  CertificationStatus = "SUPERSEDED"
)

// CanMoveTo is the status machine the database guard trigger also enforces. Terminal states never move.
func (s CertificationStatus) CanMoveTo(to CertificationStatus) bool {
	switch s {
	case CertProposed:
		return to == CertCertified || to == CertRejected || to == CertSuperseded
	case CertCertified:
		return to == CertInvalidated || to == CertRevoked || to == CertSuperseded || to == CertSuspended
	case CertSuspended:
		return to == CertInvalidated || to == CertRevoked || to == CertSuperseded
	}
	return false
}

// CertificationScopeStatement is what a certification covers. It is fixed text, not caller input.
const CertificationScopeStatement = "CERTIFIES: (a) the cap table as of the date equals the snapshot content hash; " +
	"(b) issued capital equals the sum of holder positions per class; (c) the ledger fingerprint at the time of the decision; " +
	"(d) a second person reviewed the cited evidence references."

// CertificationNotCertified is what a certification does NOT cover, stated on every response.
var CertificationNotCertified = []string{
	"holder identity: UNVERIFIED (the organisation party service is not integrated)",
	"registry acceptance: NOT_CONNECTED (no registry adapter)",
	"the legal validity of any issuance, buy-back or dividend",
	"the completeness or authenticity of the cited evidence",
}

// SystemRegisterChangeActor labels invalidations caused by the register itself. It is a constant label, not a person.
const SystemRegisterChangeActor = "system:register-change"

var (
	ErrCertificationNotFound   = errors.New("cap table certification not found")
	ErrCertificationStatus     = errors.New("cap table certification is not in a status that allows this step")
	ErrCertificationChecker    = errors.New("the checker must be a different person from the maker and from the person who certified the snapshot")
	// Directive 083 C2, decided 29 Dec 2026 (Q13): a person who executed a counted transaction cannot certify.
	ErrCertificationExecutor = errors.New("the checker took effect a transaction counted in this cap table and cannot certify it")
	ErrCertificationOpen       = errors.New("a certified cap table certification already exists for this entity and date; revoke it first")
	ErrCertificationStale      = errors.New("the register has changed since the snapshot was certified (ledger fingerprint or cap table drift); certify the cap table again")
	ErrCertificationNoEvidence = errors.New("at least one evidence reference is required")
	ErrCertificationEvidence   = errors.New("an evidence reference is unknown, belongs to another legal entity, or is restricted or superseded")
	ErrCertificationReason     = errors.New("a reason is required")

	// Directive 083 C10: approval rests on verified evidence, a population manifest and an independent attestation.
	ErrCertificationEvidenceUnverified = errors.New("no cited evidence reference is VERIFIED against the document vault (NOT_CHECKED or UNVERIFIED evidence cannot support a CERTIFIED state)")
	ErrCertificationManifestRequired   = errors.New("a population manifest reference is required to approve a certification")
	// Q11: the vault answered and the cited manifest is not what it holds.
	ErrCertificationManifestMismatch = errors.New("the population manifest reference is not in the document vault, or its content hash differs from the digest supplied")
	ErrCertificationAttestation        = errors.New("an independent attestation statement is required to approve a certification")
	// Directive 083 E4: suspension and maker-checker revocation.
	ErrSuspendEvidenceRequired    = errors.New("a protective suspension needs a reason and an evidence reference")
	ErrRevocationAlreadyRequested = errors.New("a revocation has already been requested for this certification and awaits a second person")
	ErrRevocationNotRequested     = errors.New("no revocation has been requested for this certification; the maker proposes it first")
	ErrRevocationChecker          = errors.New("the revocation approver must be a different person from the requester and from the person who suspended the certification")
)

// Gate refusal codes. The code is what a client keys on; the HTTP status is chosen by the handler.
const (
	GateCodeRequired    = "cap_table_certification_required"
	GateCodeStale       = "cap_table_certification_stale"
	GateCodeExpired     = "cap_table_certification_expired"
	GateCodeUnavailable = "cap_table_gate_unavailable"
	// GateCodeContained: directive 083 C7. While containment applies an existing certification cannot satisfy the gate.
	GateCodeContained = "cap_table_containment_active"
	// A certification that exists but is not CERTIFIED is refused with its status in lower case, prefixed.
	GateCodeStatusPrefix = "cap_table_certification_"
)

// CapTableCertification is one certification attempt of one snapshot.
type CapTableCertification struct {
	CertificationID     string              `json:"certification_id"`
	TenantID            string              `json:"tenant_id"`
	LegalEntityID       string              `json:"legal_entity_id"`
	AsOf                string              `json:"as_of"`
	SnapshotID          string              `json:"snapshot_id"`
	SnapshotContentHash string              `json:"snapshot_content_hash"`
	SnapshotCertifiedBy string              `json:"snapshot_certified_by"`
	LedgerFingerprint   string              `json:"ledger_fingerprint"`
	Status              CertificationStatus `json:"status"`
	ScopeStatement      string              `json:"scope_statement"`
	NotCertified        []string            `json:"not_certified"`
	SubmittedBy         string              `json:"submitted_by"`
	SubmittedAt         time.Time           `json:"submitted_at"`
	DecidedBy           string              `json:"decided_by,omitempty"`
	DecidedAt           *time.Time          `json:"decided_at,omitempty"`
	DecisionReason      string              `json:"decision_reason,omitempty"`
	InvalidatedAt       *time.Time          `json:"invalidated_at,omitempty"`
	InvalidatedByTxnID  string              `json:"invalidated_by_txn_id,omitempty"`
	InvalidationReason  string              `json:"invalidation_reason,omitempty"`
	RevokedBy           string              `json:"revoked_by,omitempty"`
	RevokedAt           *time.Time          `json:"revoked_at,omitempty"`
	RevokeReason        string              `json:"revoke_reason,omitempty"`
	// Directive 083 C10: recorded once at approval. The manifest reference is caller-supplied and not resolved by this
	// service (ManifestCheck says so); the attestation is the checker's own statement.
	PopulationManifestRef string `json:"population_manifest_ref,omitempty"`
	AttestationStatement  string `json:"attestation_statement,omitempty"`
	ManifestCheck         string `json:"manifest_check,omitempty"`
	// ManifestCheckReason says why the manifest is not VERIFIED (vault not configured, not a vault reference, no digest...).
	ManifestCheckReason string `json:"manifest_check_reason,omitempty"`
	// Directive 083 E4.
	SuspendedBy         string                  `json:"suspended_by,omitempty"`
	SuspendedAt         *time.Time              `json:"suspended_at,omitempty"`
	SuspendReason       string                  `json:"suspend_reason,omitempty"`
	SuspendEvidenceRef  string                  `json:"suspend_evidence_ref,omitempty"`
	RevokeRequestedBy   string                  `json:"revoke_requested_by,omitempty"`
	RevokeRequestedAt   *time.Time              `json:"revoke_requested_at,omitempty"`
	RevokeRequestReason string                  `json:"revoke_request_reason,omitempty"`
	RowVersion          int64                   `json:"row_version"`
	Evidence            []CertificationEvidence `json:"evidence"`
	// HolderIdentity and RegistryAcceptance state what this certification does not establish.
	HolderIdentity     string `json:"holder_identity"`
	RegistryAcceptance string `json:"registry_acceptance"`
}

// CertificationEvidence is a reference to register evidence. DocumentCheck is copied from the evidence row and is
// VERIFIED only if the vault verified the document when it was attached; the certification never upgrades it.
type CertificationEvidence struct {
	EvidenceID    string `json:"evidence_id"`
	DocumentCheck string `json:"document_check"`
	// Standing is UNVERIFIED unless DocumentCheck is VERIFIED.
	Standing string `json:"standing"`
}

type CertificationHistoryEntry struct {
	AuditID         int64                  `json:"audit_id"`
	CertificationID string                 `json:"certification_id"`
	Action          string                 `json:"action"`
	ActorID         string                 `json:"actor_id"`
	FromStatus      string                 `json:"from_status"`
	ToStatus        string                 `json:"to_status"`
	RowVersion      int64                  `json:"row_version"`
	CorrelationID   string                 `json:"correlation_id,omitempty"`
	Detail          map[string]interface{} `json:"detail"`
	At              time.Time              `json:"at"`
}

type SubmitCertificationRequest struct {
	SnapshotID  string   `json:"snapshot_id"`
	EvidenceIDs []string `json:"evidence_ids"`
}

type DecideCertificationRequest struct {
	Reason string `json:"reason,omitempty"`
	// Required to approve (directive 083 C10); ignored on reject.
	PopulationManifestRef string `json:"population_manifest_ref,omitempty"`
	AttestationStatement  string `json:"attestation_statement,omitempty"`
	// Q11 (decided 29 Dec 2026): the document vault resolves the manifest. The digest is the SHA-256 of the manifest the
	// approver holds; without it the vault is asked only whether the version exists, and nothing is claimed as VERIFIED.
	PopulationManifestDigestSHA256 string `json:"population_manifest_digest_sha256,omitempty"`
	// ManifestLookup is set by the handler from the vault answer, never from the request body.
	ManifestLookup *ManifestLookup `json:"-"`
}

// ManifestLookup is what the document vault said about the cited population manifest. Check is VERIFIED only when the vault
// holds the committed version and its content hash equals the digest supplied; every other outcome is UNVERIFIED with the
// reason, so an answer that could not be had is never read as a pass.
type ManifestLookup struct {
	Check  string                 `json:"check"`
	Reason string                 `json:"reason,omitempty"`
	Detail map[string]interface{} `json:"detail,omitempty"`
}

// SuspendCertificationRequest is a protective suspension of reliance (directive 083 E4): reason and evidence mandatory.
type SuspendCertificationRequest struct {
	Reason      string `json:"reason"`
	EvidenceRef string `json:"evidence_ref"`
}

// ApproveRevocationRequest is the second person's approval of a requested revocation.
type ApproveRevocationRequest struct {
	Reason string `json:"reason,omitempty"`
}

type RevokeCertificationRequest struct {
	Reason string `json:"reason"`
}

// DecorateCertification fills the fixed, non-stored statements.
func (c *CapTableCertification) Decorate() {
	c.ScopeStatement = CertificationScopeStatement
	c.NotCertified = CertificationNotCertified
	c.HolderIdentity = "UNVERIFIED"
	c.RegistryAcceptance = "NOT_CONNECTED"
	c.ManifestCheck = ""
	if c.PopulationManifestRef != "" {
		c.ManifestCheck = "UNVERIFIED"
	}
	for i := range c.Evidence {
		c.Evidence[i].Standing = "UNVERIFIED"
		if c.Evidence[i].DocumentCheck == "VERIFIED" {
			c.Evidence[i].Standing = "VERIFIED"
		}
	}
}

// FingerprintTxn is one ledger row as the fingerprint sees it.
type FingerprintTxn struct {
	TxnID         string
	Status        string // raw status; EFFECTIVE and REGISTERED are the same counted state
	ReversesTxnID string
}

// FingerprintClass is one share class as the fingerprint sees it.
type FingerprintClass struct {
	ShareClassID       string
	AuthorizedQuantity int64
	Status             string
}

// LedgerFingerprint is a sha256 over the counted ledger up to the date plus the entity's class set. It is stricter than
// SnapshotDrift (which counts positions only): a change of authorised quantity, a class opened or closed, a new
// transaction, or a reversal all change it. Registering a transaction (EFFECTIVE to REGISTERED) does not, because it does
// not change the ledger. The input order does not matter.
func LedgerFingerprint(txns []FingerprintTxn, classes []FingerprintClass) string {
	lines := make([]string, 0, len(txns)+len(classes))
	for _, t := range txns {
		st := t.Status
		if st == string(ShareTxnEffective) || st == string(ShareTxnRegistered) {
			st = "COUNTED"
		}
		lines = append(lines, fmt.Sprintf("T|%s|%s|%s", t.TxnID, st, t.ReversesTxnID))
	}
	for _, c := range classes {
		lines = append(lines, fmt.Sprintf("C|%s|%d|%s", c.ShareClassID, c.AuthorizedQuantity, c.Status))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// DistinctPrincipals reports whether b is a different person from every one of a (normalised like filing attestation).
func DistinctPrincipals(b string, a ...string) bool {
	nb := NormalizeSubject(b)
	if nb == "" {
		return false
	}
	for _, x := range a {
		if NormalizeSubject(x) == nb {
			return false
		}
	}
	return true
}

// GateUsable is the answer of the gate check, also served by GET /v1/cap-table-certifications/current.
type GateUsable struct {
	Usable          bool     `json:"usable"`
	ReasonCodes     []string `json:"reason_codes"`
	CertificationID string   `json:"certification_id,omitempty"`
	Status          string   `json:"status,omitempty"`
	LegalEntityID   string   `json:"legal_entity_id"`
	AsOf            string   `json:"as_of"`
	// Healed is true when this check found a CERTIFIED row stale and recorded the invalidation.
	Healed         bool   `json:"healed,omitempty"`
	HolderIdentity string `json:"holder_identity"`
	RegistryAccept string `json:"registry_acceptance"`
	// ContainmentScope is ENTITY or TENANT_WIDE when containment made the certification unusable (directive 083 C7).
	ContainmentScope string `json:"containment_scope,omitempty"`
}
