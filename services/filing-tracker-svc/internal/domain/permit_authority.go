package domain

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// ZS-LEG-DEC-055 L14, L15, S8: authoritative references, the unverified label on every authority act, and the
// object check that alone can make evidence VERIFIED.

const (
	// VerificationUnverified labels every authority act this register holds. No authority adapter exists, so nothing
	// here has been checked with a regulator: the record is evidence of what was entered, not confirmation.
	VerificationUnverified = "UNVERIFIED"
	// AuthorityAdapterNotConnected says why: there is no real authority adapter, and no regulator is ever called.
	AuthorityAdapterNotConnected = "NOT_CONNECTED"
)

var (
	ErrPermitSubmissionRefNotGrant = errors.New("a submission reference is not proof of grant: the permit number must be the authority's own, and it cannot be the submission reference")
	ErrAuthorityReferenceInvalid   = errors.New("authority reference is invalid")
	ErrReferenceJurisdiction       = errors.New("the reference jurisdiction must be the permit's jurisdiction")
)

// Authority reference types. The list is deliberately not extended: anything else an authority issues is OTHER, named
// in reference_label.
const (
	RefTypePermitNumber  = "PERMIT_NUMBER"
	RefTypeSubmissionRef = "SUBMISSION_REFERENCE"
	RefTypeOther         = "OTHER"
)

// AuthorityReferenceRequest records a reference an authority issued: who, what kind, where, when, and the evidence.
type AuthorityReferenceRequest struct {
	IssuingAuthority string `json:"issuing_authority"`
	ReferenceType    string `json:"reference_type"`
	// ReferenceLabel names an OTHER reference in free text. It is required for OTHER and refused otherwise.
	ReferenceLabel string `json:"reference_label,omitempty"`
	ReferenceValue string `json:"reference_value"`
	JurisdictionID string `json:"jurisdiction_id"`
	ReferenceDate  string `json:"reference_date"`
	EvidenceRef    string `json:"evidence_ref"`
	EvidenceDigest string `json:"evidence_digest,omitempty"`
}

func (r *AuthorityReferenceRequest) Validate(today string) error {
	r.IssuingAuthority, r.ReferenceType = strings.TrimSpace(r.IssuingAuthority), strings.ToUpper(strings.TrimSpace(r.ReferenceType))
	r.ReferenceLabel, r.ReferenceValue = strings.TrimSpace(r.ReferenceLabel), strings.TrimSpace(r.ReferenceValue)
	r.JurisdictionID, r.ReferenceDate = strings.TrimSpace(r.JurisdictionID), strings.TrimSpace(r.ReferenceDate)
	r.EvidenceRef, r.EvidenceDigest = strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.EvidenceDigest)
	switch {
	case r.IssuingAuthority == "":
		return errors.New("issuing_authority is required")
	case r.ReferenceType != RefTypePermitNumber && r.ReferenceType != RefTypeSubmissionRef && r.ReferenceType != RefTypeOther:
		return errors.New("reference_type must be PERMIT_NUMBER, SUBMISSION_REFERENCE or OTHER")
	case r.ReferenceType == RefTypeOther && r.ReferenceLabel == "":
		return errors.New("reference_label is required for an OTHER reference: say what the authority calls it")
	case r.ReferenceType != RefTypeOther && r.ReferenceLabel != "":
		return errors.New("reference_label is only for an OTHER reference")
	case len(r.ReferenceLabel) > 200:
		return errors.New("reference_label is at most 200 characters")
	case r.ReferenceValue == "" || len(r.ReferenceValue) > 200:
		return errors.New("reference_value is required (at most 200 characters)")
	case r.JurisdictionID == "":
		return errors.New("jurisdiction_id is required")
	case !isDate(r.ReferenceDate) || r.ReferenceDate > today:
		return errors.New("reference_date must be a date (YYYY-MM-DD) not in the future")
	case r.EvidenceRef == "":
		return errors.New("evidence_ref is required: an authority reference is recorded against its evidence")
	case r.EvidenceDigest != "" && !ValidDigest(r.EvidenceDigest):
		return errors.New("evidence_digest must be a lower-case hex SHA-256")
	}
	return nil
}

// AuthorityReference is one recorded reference. It is append-only. ProvesGrant is always false: no reference, of any
// type, establishes that a permit was granted; only the recorded grant (permit number, issue date, grant evidence
// independently verified against the vault) does that, and even then nothing is confirmed with the authority.
type AuthorityReference struct {
	ReferenceID      string    `json:"reference_id"`
	PermitID         string    `json:"permit_id"`
	IssuingAuthority string    `json:"issuing_authority"`
	ReferenceType    string    `json:"reference_type"`
	ReferenceLabel   string    `json:"reference_label,omitempty"`
	ReferenceValue   string    `json:"reference_value"`
	JurisdictionID   string    `json:"jurisdiction_id"`
	ReferenceDate    string    `json:"reference_date"`
	EvidenceRef      string    `json:"evidence_ref"`
	EvidenceDigest   string    `json:"evidence_digest,omitempty"`
	RecordedBy       string    `json:"recorded_by"`
	RecordedAt       time.Time `json:"recorded_at"`
}

// withAuthorityLabel flattens v with the L15 label and, for references, the not-proof-of-grant flag.
func withAuthorityLabel(v interface{}, extra map[string]interface{}) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	m["verification_status"] = json.RawMessage(`"` + VerificationUnverified + `"`)
	m["authority_adapter"] = json.RawMessage(`"` + AuthorityAdapterNotConnected + `"`)
	for k, e := range extra {
		eb, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		m[k] = eb
	}
	return json.Marshal(m)
}

func (r AuthorityReference) MarshalJSON() ([]byte, error) {
	type plain AuthorityReference
	return withAuthorityLabel(plain(r), map[string]interface{}{"proves_grant": false})
}

func (c PermitChangeRequest) MarshalJSON() ([]byte, error) {
	type plain PermitChangeRequest
	return withAuthorityLabel(plain(c), nil)
}

func (f AuthorityFact) MarshalJSON() ([]byte, error) {
	type plain AuthorityFact
	return withAuthorityLabel(plain(f), nil)
}

func (r RenewalRecord) MarshalJSON() ([]byte, error) {
	type plain RenewalRecord
	return withAuthorityLabel(plain(r), nil)
}

// ---- S8: the object check ----

// Reasons an evidence object check can end. Only CheckVerified lets evidence be VERIFIED.
const (
	CheckVerified       = "VERIFIED"
	CheckNotConnected   = "VAULT_NOT_CONNECTED"
	CheckObjectMissing  = "OBJECT_MISSING"
	CheckDigestMismatch = "DIGEST_MISMATCH"
	CheckNoVersion      = "OBJECT_VERSION_MISSING"
	CheckVaultError     = "VAULT_ERROR"
	CheckBadDigest      = "RECOMPUTED_DIGEST_INVALID"
)

var ErrVaultNotConnected = errors.New("document vault verification is not connected")

// ObjectCheck is what a verifier found: the object's immutable version and the SHA-256 it recomputed over the bytes it
// fetched (never a digest the vault merely reports).
type ObjectCheck struct {
	Found            bool
	ObjectVersion    string
	RecomputedDigest string // lower-case hex SHA-256 of the fetched content
}

// ObjectVerifier fetches the authorised, immutable vault object behind a document reference and recomputes its digest.
// It returns ErrVaultNotConnected when no vault is wired. The default, NotConnectedVerifier, never finds anything.
type ObjectVerifier interface {
	FetchAndDigest(ctx context.Context, tenantID, documentRef string) (ObjectCheck, error)
}

// NotConnectedVerifier is the default: it can never produce a VERIFIED outcome.
type NotConnectedVerifier struct{}

func (NotConnectedVerifier) FetchAndDigest(context.Context, string, string) (ObjectCheck, error) {
	return ObjectCheck{}, ErrVaultNotConnected
}

// EvaluateObjectCheck decides the outcome. It returns CheckVerified only when the object exists, has a version and its
// recomputed digest equals the recorded one, compared in constant time. Everything else is a reason code that blocks.
func EvaluateObjectCheck(expectedDigest string, c ObjectCheck, err error) string {
	switch {
	case errors.Is(err, ErrVaultNotConnected):
		return CheckNotConnected
	case err != nil:
		return CheckVaultError
	case !c.Found:
		return CheckObjectMissing
	case strings.TrimSpace(c.ObjectVersion) == "":
		return CheckNoVersion
	case !ValidDigest(c.RecomputedDigest) || !ValidDigest(expectedDigest):
		return CheckBadDigest
	}
	a, e1 := hex.DecodeString(c.RecomputedDigest)
	b, e2 := hex.DecodeString(expectedDigest)
	if e1 != nil || e2 != nil || subtle.ConstantTimeCompare(a, b) != 1 {
		return CheckDigestMismatch
	}
	return CheckVerified
}

// EvidenceCheckError is returned when a VERIFIED decision cannot be made. Code is a stable reason code.
type EvidenceCheckError struct{ Code string }

func (e *EvidenceCheckError) Error() string {
	return "evidence cannot be verified: " + e.Code + " (the vault object was not fetched and matched against the recorded digest)"
}
