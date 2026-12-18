package domain

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// LegalEvidenceManifest is a manifest KIND, not a new aggregate: it is an
// EvidenceManifest with scenario_type LEGAL_EVIDENCE whose records are pushed by
// a legal service (not pulled from source services) and whose seal is the same
// flat SHA-256 as every other manifest (ManifestChecksum). Spec: Legal
// LegalEvidenceManifest ("source digests, approvals, signatures, external
// acknowledgements and target-domain references"), LEG-CTRL-034, LEG-CTRL-039,
// negative paths T49 and T50.
//
// What is sealed. The first record is a LEGAL_HEADER carrying subject, purpose
// and access expiry, so those facts are covered by the seal, not just columns.
// Every item is one record; the snapshot is the normalised item as stored.
//
// What is NOT claimed. The service never invents a digest. A source digest is
// VERIFIED only when the caller supplied the content and this service recomputed
// the SHA-256 itself; any other VERIFIED claim is recorded as attested by the
// calling principal (basis SOURCE_SERVICE_ATTESTED) and requires verified_by,
// verified_at and evidence_ref. Signatures, approvals and acknowledgements are
// never cryptographically verified here.

const ScenarioLegalEvidence ScenarioType = "LEGAL_EVIDENCE"

// Legal source types (manifest_records.source_type).
const (
	SourceLegalHeader           SourceType = "LEGAL_HEADER"
	SourceLegalSourceDigest     SourceType = "LEGAL_SOURCE_DIGEST"
	SourceLegalApproval         SourceType = "LEGAL_APPROVAL"
	SourceLegalSignature        SourceType = "LEGAL_SIGNATURE"
	SourceLegalExternalAck      SourceType = "LEGAL_EXTERNAL_ACK"
	SourceLegalTargetRef        SourceType = "LEGAL_TARGET_REF"
	legalSchemaVersion                     = "1.0"
	maxLegalRefLen                         = 200
	maxLegalItems                          = 500
	maxLegalDecodedContentBytes            = 8 << 20
)

type LegalPurpose string

const (
	// PurposeAction covers a material legal action (e.g. contract execution).
	PurposeAction LegalPurpose = "ACTION"
	// PurposeExport covers an export package (e.g. matter archive); it must
	// carry source digests and an access expiry (LEG-CTRL-039, T50).
	PurposeExport LegalPurpose = "EXPORT"
)

func (p LegalPurpose) Valid() bool { return p == PurposeAction || p == PurposeExport }

type VerificationStatus string

const (
	VerificationVerified   VerificationStatus = "VERIFIED"
	VerificationUnverified VerificationStatus = "UNVERIFIED"
	VerificationNotChecked VerificationStatus = "NOT_CHECKED"
)

type VerificationBasis string

const (
	BasisNone                VerificationBasis = "NONE"
	BasisServiceRecomputed   VerificationBasis = "SERVICE_RECOMPUTED_DIGEST"
	BasisSourceServiceAttest VerificationBasis = "SOURCE_SERVICE_ATTESTED"
)

// VerificationClaim is what a calling legal service may state about an item.
type VerificationClaim struct {
	Status      VerificationStatus `json:"status,omitempty"`
	VerifiedBy  string             `json:"verified_by,omitempty"`
	VerifiedAt  *time.Time         `json:"verified_at,omitempty"`
	EvidenceRef string             `json:"evidence_ref,omitempty"`
}

// Verification is the stored, normalised outcome.
type Verification struct {
	Status      VerificationStatus `json:"status"`
	Basis       VerificationBasis  `json:"basis"`
	VerifiedBy  string             `json:"verified_by,omitempty"`
	VerifiedAt  *time.Time         `json:"verified_at,omitempty"`
	EvidenceRef string             `json:"evidence_ref,omitempty"`
	// AttestedByPrincipal is the verified caller who made the claim.
	AttestedByPrincipal string `json:"attested_by_principal,omitempty"`
}

type LegalSourceDigestInput struct {
	Ref          string            `json:"ref"`
	DigestSHA256 string            `json:"digest_sha256"`
	Description  string            `json:"description,omitempty"`
	ContentB64   string            `json:"content_base64,omitempty"` // optional: lets the service recompute the digest
	Verification VerificationClaim `json:"verification,omitempty"`
}

type LegalApprovalInput struct {
	ApprovalRef  string            `json:"approval_ref"`
	Approver     string            `json:"approver,omitempty"`
	DecidedAt    *time.Time        `json:"decided_at,omitempty"`
	EvidenceRef  string            `json:"evidence_ref,omitempty"`
	Verification VerificationClaim `json:"verification,omitempty"`
}

type LegalSignatureInput struct {
	SignatureRef         string            `json:"signature_ref"`
	Signer               string            `json:"signer,omitempty"`
	Provider             string            `json:"provider,omitempty"`
	SignedArtifactDigest string            `json:"signed_artifact_digest"`
	SignedAt             *time.Time        `json:"signed_at,omitempty"`
	EvidenceRef          string            `json:"evidence_ref,omitempty"`
	Verification         VerificationClaim `json:"verification,omitempty"`
}

type LegalExternalAckInput struct {
	AckRef        string            `json:"ack_ref"`
	ExternalParty string            `json:"external_party"`
	ReceivedAt    *time.Time        `json:"received_at,omitempty"`
	EvidenceRef   string            `json:"evidence_ref,omitempty"`
	Verification  VerificationClaim `json:"verification,omitempty"`
}

type LegalTargetRef struct {
	Domain  string `json:"domain"`
	RefType string `json:"ref_type"`
	RefID   string `json:"ref_id"`
}

// CreateLegalManifestRequest is the push contract for legal services.
type CreateLegalManifestRequest struct {
	TenantID        string       `json:"tenant_id"`
	LegalEntityID   string       `json:"legal_entity_id"`
	SubjectType     string       `json:"subject_type"` // e.g. CONTRACT, CONTRACT_VERSION, LEGAL_MATTER
	SubjectID       string       `json:"subject_id"`
	Purpose         LegalPurpose `json:"purpose"`
	AccessExpiresAt *time.Time   `json:"access_expires_at,omitempty"`

	SourceDigests            []LegalSourceDigestInput `json:"source_digests,omitempty"`
	Approvals                []LegalApprovalInput     `json:"approvals,omitempty"`
	Signatures               []LegalSignatureInput    `json:"signatures,omitempty"`
	ExternalAcknowledgements []LegalExternalAckInput  `json:"external_acknowledgements,omitempty"`
	TargetDomainRefs         []LegalTargetRef         `json:"target_domain_refs,omitempty"`
}

// Stored snapshots (what is sealed).

type LegalHeaderSnapshot struct {
	SchemaVersion   string       `json:"schema_version"`
	SubjectType     string       `json:"subject_type"`
	SubjectID       string       `json:"subject_id"`
	Purpose         LegalPurpose `json:"purpose"`
	AccessExpiresAt *time.Time   `json:"access_expires_at,omitempty"`
}

type LegalSourceDigestSnapshot struct {
	Ref          string       `json:"ref"`
	DigestSHA256 string       `json:"digest_sha256"`
	Description  string       `json:"description,omitempty"`
	Verification Verification `json:"verification"`
}

type LegalApprovalSnapshot struct {
	ApprovalRef  string       `json:"approval_ref"`
	Approver     string       `json:"approver,omitempty"`
	DecidedAt    *time.Time   `json:"decided_at,omitempty"`
	EvidenceRef  string       `json:"evidence_ref,omitempty"`
	Verification Verification `json:"verification"`
}

type LegalSignatureSnapshot struct {
	SignatureRef         string       `json:"signature_ref"`
	Signer               string       `json:"signer,omitempty"`
	Provider             string       `json:"provider,omitempty"`
	SignedArtifactDigest string       `json:"signed_artifact_digest"`
	SignedAt             *time.Time   `json:"signed_at,omitempty"`
	EvidenceRef          string       `json:"evidence_ref,omitempty"`
	Verification         Verification `json:"verification"`
}

type LegalExternalAckSnapshot struct {
	AckRef        string       `json:"ack_ref"`
	ExternalParty string       `json:"external_party"`
	ReceivedAt    *time.Time   `json:"received_at,omitempty"`
	EvidenceRef   string       `json:"evidence_ref,omitempty"`
	Verification  Verification `json:"verification"`
}

// ErrIdempotencyKeyConflict: the Idempotency-Key was already used for a
// different legal manifest request.
var ErrIdempotencyKeyConflict = errors.New("idempotency key reused with a different legal manifest request")

// LegalRequestHash fingerprints a legal manifest request for idempotent replay:
// SHA-256 of the canonical JSON of the decoded request. The principal is not
// part of it (the key is scoped to the tenant).
func LegalRequestHash(req CreateLegalManifestRequest) string {
	raw, _ := json.Marshal(req)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

var (
	ErrLegalInvalid = errors.New("invalid legal evidence manifest request")

	subjectTypeRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,39}$`)
	sha256HexRe   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// LegalInvalidError carries the offending field for the 400 response.
type LegalInvalidError struct{ Field, Reason string }

func (e *LegalInvalidError) Error() string { return e.Field + ": " + e.Reason }
func (e *LegalInvalidError) Unwrap() error { return ErrLegalInvalid }

func bad(field, reason string) error { return &LegalInvalidError{Field: field, Reason: reason} }

func checkRef(field, v string, required bool) error {
	if strings.TrimSpace(v) == "" {
		if required {
			return bad(field, "required")
		}
		return nil
	}
	if len(v) > maxLegalRefLen {
		return bad(field, fmt.Sprintf("longer than %d characters", maxLegalRefLen))
	}
	return nil
}

func normDigest(field, v string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(v))
	if !sha256HexRe.MatchString(d) {
		return "", bad(field, "must be a 64-character hexadecimal SHA-256 digest")
	}
	return d, nil
}

// normVerification applies the "VERIFIED only if the data supports it" rule.
// recomputed is true only when this service itself recomputed the digest.
func normVerification(field string, c VerificationClaim, principal string, recomputed bool) (Verification, error) {
	if recomputed {
		return Verification{Status: VerificationVerified, Basis: BasisServiceRecomputed}, nil
	}
	switch c.Status {
	case "", VerificationNotChecked:
		return Verification{Status: VerificationNotChecked, Basis: BasisNone}, nil
	case VerificationUnverified:
		return Verification{Status: VerificationUnverified, Basis: BasisNone, EvidenceRef: c.EvidenceRef}, nil
	case VerificationVerified:
		if strings.TrimSpace(c.VerifiedBy) == "" || c.VerifiedAt == nil || strings.TrimSpace(c.EvidenceRef) == "" {
			return Verification{}, bad(field+".verification",
				"VERIFIED requires verified_by, verified_at and evidence_ref (or content_base64 for a source digest); otherwise use UNVERIFIED or NOT_CHECKED")
		}
		if len(c.VerifiedBy) > maxLegalRefLen || len(c.EvidenceRef) > maxLegalRefLen {
			return Verification{}, bad(field+".verification", "verified_by/evidence_ref too long")
		}
		return Verification{Status: VerificationVerified, Basis: BasisSourceServiceAttest, VerifiedBy: c.VerifiedBy,
			VerifiedAt: c.VerifiedAt, EvidenceRef: c.EvidenceRef, AttestedByPrincipal: principal}, nil
	default:
		return Verification{}, bad(field+".verification.status", "must be VERIFIED, UNVERIFIED or NOT_CHECKED")
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // snapshot types are plain structs; cannot fail
	}
	return b
}

// BuildLegalRecords validates the request and returns the records to seal
// (header first, then items in request order). now is injected for tests.
func BuildLegalRecords(req CreateLegalManifestRequest, principal string, now time.Time) ([]ManifestRecord, error) {
	if !subjectTypeRe.MatchString(req.SubjectType) {
		return nil, bad("subject_type", "must be an upper-case token such as CONTRACT, CONTRACT_VERSION or LEGAL_MATTER")
	}
	if err := checkRef("subject_id", req.SubjectID, true); err != nil {
		return nil, err
	}
	if !req.Purpose.Valid() {
		return nil, bad("purpose", "must be ACTION or EXPORT")
	}
	n := len(req.SourceDigests) + len(req.Approvals) + len(req.Signatures) + len(req.ExternalAcknowledgements) + len(req.TargetDomainRefs)
	if n == 0 {
		return nil, bad("items", "at least one source digest, approval, signature, acknowledgement or target reference is required")
	}
	if n > maxLegalItems {
		return nil, bad("items", fmt.Sprintf("more than %d items", maxLegalItems))
	}
	if req.AccessExpiresAt != nil && !req.AccessExpiresAt.After(now) {
		return nil, bad("access_expires_at", "must be in the future")
	}
	if req.Purpose == PurposeExport {
		if req.AccessExpiresAt == nil {
			return nil, bad("access_expires_at", "required for an export package (LEG-CTRL-039, T50)")
		}
		if len(req.SourceDigests) == 0 {
			return nil, bad("source_digests", "an export package requires at least one source digest (LEG-CTRL-039, T50)")
		}
	}

	var recs []ManifestRecord
	add := func(t SourceType, id string, snap any) {
		recs = append(recs, ManifestRecord{SourceType: t, SourceRecordID: id, RecordSnapshot: mustJSON(snap)})
	}
	add(SourceLegalHeader, req.SubjectType+":"+req.SubjectID, LegalHeaderSnapshot{
		SchemaVersion: legalSchemaVersion, SubjectType: req.SubjectType, SubjectID: req.SubjectID,
		Purpose: req.Purpose, AccessExpiresAt: req.AccessExpiresAt})

	for i, it := range req.SourceDigests {
		f := fmt.Sprintf("source_digests[%d]", i)
		if err := checkRef(f+".ref", it.Ref, true); err != nil {
			return nil, err
		}
		d, err := normDigest(f+".digest_sha256", it.DigestSHA256)
		if err != nil {
			return nil, err
		}
		recomputed := false
		if it.ContentB64 != "" {
			if base64.StdEncoding.DecodedLen(len(it.ContentB64)) > maxLegalDecodedContentBytes {
				return nil, bad(f+".content_base64", "content too large to recompute")
			}
			raw, derr := base64.StdEncoding.DecodeString(it.ContentB64)
			if derr != nil {
				return nil, bad(f+".content_base64", "not valid base64")
			}
			sum := sha256.Sum256(raw)
			if hex.EncodeToString(sum[:]) != d {
				return nil, bad(f+".digest_sha256", "does not match the SHA-256 of the supplied content")
			}
			recomputed = true
		}
		v, err := normVerification(f, it.Verification, principal, recomputed)
		if err != nil {
			return nil, err
		}
		add(SourceLegalSourceDigest, it.Ref, LegalSourceDigestSnapshot{Ref: it.Ref, DigestSHA256: d, Description: it.Description, Verification: v})
	}
	for i, it := range req.Approvals {
		f := fmt.Sprintf("approvals[%d]", i)
		if err := checkRef(f+".approval_ref", it.ApprovalRef, true); err != nil {
			return nil, err
		}
		if err := checkRef(f+".approver", it.Approver, false); err != nil {
			return nil, err
		}
		v, err := normVerification(f, it.Verification, principal, false)
		if err != nil {
			return nil, err
		}
		add(SourceLegalApproval, it.ApprovalRef, LegalApprovalSnapshot{ApprovalRef: it.ApprovalRef, Approver: it.Approver,
			DecidedAt: it.DecidedAt, EvidenceRef: it.EvidenceRef, Verification: v})
	}
	for i, it := range req.Signatures {
		f := fmt.Sprintf("signatures[%d]", i)
		if err := checkRef(f+".signature_ref", it.SignatureRef, true); err != nil {
			return nil, err
		}
		d, err := normDigest(f+".signed_artifact_digest", it.SignedArtifactDigest)
		if err != nil {
			return nil, err
		}
		v, err := normVerification(f, it.Verification, principal, false)
		if err != nil {
			return nil, err
		}
		add(SourceLegalSignature, it.SignatureRef, LegalSignatureSnapshot{SignatureRef: it.SignatureRef, Signer: it.Signer,
			Provider: it.Provider, SignedArtifactDigest: d, SignedAt: it.SignedAt, EvidenceRef: it.EvidenceRef, Verification: v})
	}
	for i, it := range req.ExternalAcknowledgements {
		f := fmt.Sprintf("external_acknowledgements[%d]", i)
		if err := checkRef(f+".ack_ref", it.AckRef, true); err != nil {
			return nil, err
		}
		if err := checkRef(f+".external_party", it.ExternalParty, true); err != nil {
			return nil, err
		}
		v, err := normVerification(f, it.Verification, principal, false)
		if err != nil {
			return nil, err
		}
		add(SourceLegalExternalAck, it.AckRef, LegalExternalAckSnapshot{AckRef: it.AckRef, ExternalParty: it.ExternalParty,
			ReceivedAt: it.ReceivedAt, EvidenceRef: it.EvidenceRef, Verification: v})
	}
	for i, it := range req.TargetDomainRefs {
		f := fmt.Sprintf("target_domain_refs[%d]", i)
		for _, p := range [][2]string{{f + ".domain", it.Domain}, {f + ".ref_type", it.RefType}, {f + ".ref_id", it.RefID}} {
			if err := checkRef(p[0], p[1], true); err != nil {
				return nil, err
			}
		}
		add(SourceLegalTargetRef, it.Domain+":"+it.RefType+":"+it.RefID, it)
	}
	return recs, nil
}

// ── Readiness ────────────────────────────────────────────────────────────────

// Readiness reason codes. A caller gating on readiness treats ready=false as a
// block (T49 certification, T50 release).
const (
	ReasonNoSealedManifest    = "NO_SEALED_MANIFEST"
	ReasonSealInvalid         = "SEAL_INVALID"
	ReasonSignedDigestMissing = "SIGNED_ARTIFACT_DIGEST_NOT_COVERED"
	ReasonSignatureNotVerif   = "SIGNATURE_NOT_VERIFIED"
	ReasonNoSourceDigest      = "NO_SOURCE_DIGEST"
	ReasonNoSignature         = "NO_SIGNATURE"
	ReasonAccessExpiryMissing = "ACCESS_EXPIRY_MISSING"
	ReasonAccessExpired       = "ACCESS_EXPIRED"
)

type ReadinessQuery struct {
	SubjectType          string
	SubjectID            string
	Purpose              LegalPurpose
	SignedArtifactDigest string // optional, lower-case hex
	RequireVerified      bool
}

// LegalCandidate is one stored manifest plus its records, newest first.
type LegalCandidate struct {
	Manifest EvidenceManifest
	Records  []ManifestRecord
}

type ReadinessResult struct {
	Ready                      bool       `json:"ready"`
	SubjectType                string     `json:"subject_type"`
	SubjectID                  string     `json:"subject_id"`
	Purpose                    string     `json:"purpose"`
	ManifestID                 string     `json:"manifest_id,omitempty"`
	ChecksumSHA256             string     `json:"checksum_sha256,omitempty"`
	SealValid                  bool       `json:"seal_valid"`
	CoversSignedArtifactDigest bool       `json:"covers_signed_artifact_digest"`
	SignatureVerified          bool       `json:"signature_verified"`
	SourceDigestCount          int        `json:"source_digest_count"`
	AccessExpiresAt            *time.Time `json:"access_expires_at,omitempty"`
	Reasons                    []string   `json:"reasons"`
	CandidatesEvaluated        int        `json:"candidates_evaluated"`
	EvaluatedAt                time.Time  `json:"evaluated_at"`
}

// EvaluateReadiness decides readiness from stored manifests. It recomputes the
// seal from the records (never trusts the stored checksum alone) and reports the
// first manifest that satisfies every rule; if none does, the reasons of the
// newest candidate. Candidates must be GENERATED LEGAL_EVIDENCE manifests of the
// same entity, subject and purpose, newest first.
func EvaluateReadiness(q ReadinessQuery, candidates []LegalCandidate, now time.Time) ReadinessResult {
	res := ReadinessResult{SubjectType: q.SubjectType, SubjectID: q.SubjectID, Purpose: string(q.Purpose),
		Reasons: []string{}, CandidatesEvaluated: len(candidates), EvaluatedAt: now}
	if len(candidates) == 0 {
		res.Reasons = []string{ReasonNoSealedManifest}
		return res
	}
	var first *ReadinessResult
	for _, c := range candidates {
		r := evaluateOne(q, c, now)
		r.CandidatesEvaluated = len(candidates)
		r.EvaluatedAt = now
		if r.Ready {
			return r
		}
		if first == nil {
			rr := r
			first = &rr
		}
	}
	return *first
}

func evaluateOne(q ReadinessQuery, c LegalCandidate, now time.Time) ReadinessResult {
	res := ReadinessResult{SubjectType: q.SubjectType, SubjectID: q.SubjectID, Purpose: string(q.Purpose),
		ManifestID: c.Manifest.ManifestID, Reasons: []string{}}
	stored := ""
	if c.Manifest.ChecksumSHA256 != nil {
		stored = *c.Manifest.ChecksumSHA256
	}
	res.ChecksumSHA256 = stored
	res.AccessExpiresAt = c.Manifest.AccessExpiresAt
	res.SealValid = stored != "" && ManifestChecksum(c.Records) == stored
	if !res.SealValid {
		res.Reasons = append(res.Reasons, ReasonSealInvalid)
		return res
	}
	var haveSig, covers, coversVerified bool
	for _, r := range c.Records {
		switch r.SourceType {
		case SourceLegalSourceDigest:
			res.SourceDigestCount++
		case SourceLegalSignature:
			haveSig = true
			var s LegalSignatureSnapshot
			if json.Unmarshal(r.RecordSnapshot, &s) != nil {
				continue
			}
			if q.SignedArtifactDigest != "" && s.SignedArtifactDigest == q.SignedArtifactDigest {
				covers = true
				if s.Verification.Status == VerificationVerified {
					coversVerified = true
				}
			}
		}
	}
	res.CoversSignedArtifactDigest = covers
	res.SignatureVerified = coversVerified
	if q.SignedArtifactDigest != "" {
		if !covers {
			res.Reasons = append(res.Reasons, ReasonSignedDigestMissing)
		} else if q.RequireVerified && !coversVerified {
			res.Reasons = append(res.Reasons, ReasonSignatureNotVerif)
		}
	} else if !haveSig && q.Purpose == PurposeAction {
		// No digest asked for and nothing signed: an ACTION manifest with no
		// signature gives a signing gate nothing to rely on.
		res.Reasons = append(res.Reasons, ReasonNoSignature)
	}
	if q.Purpose == PurposeExport {
		if res.SourceDigestCount == 0 {
			res.Reasons = append(res.Reasons, ReasonNoSourceDigest)
		}
		switch {
		case c.Manifest.AccessExpiresAt == nil:
			res.Reasons = append(res.Reasons, ReasonAccessExpiryMissing)
		case !c.Manifest.AccessExpiresAt.After(now):
			res.Reasons = append(res.Reasons, ReasonAccessExpired)
		}
	}
	res.Ready = len(res.Reasons) == 0
	return res
}
