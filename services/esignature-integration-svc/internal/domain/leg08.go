package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"
)

// LEG-08 spec closure: envelope outcomes beyond SENT/DELIVERED/SIGNED/VOIDED, the
// digest-bound signer set, signer authority, certificate validation, signed
// artifact verification and the per-envelope audit trail.

const (
	EnvelopeDeclined       = "DECLINED"
	EnvelopeExpired        = "EXPIRED"
	EnvelopePendingUnknown = "PENDING_UNKNOWN"
)

// Approval check results, recorded on the envelope when it is sent.
const (
	ApprovalNotChecked    = "NOT_CHECKED"
	ApprovalNotConfigured = "NOT_CONFIGURED"
	ApprovalVerified      = "VERIFIED"
	ApprovalRejected      = "REJECTED"
)

// Signer authority states, set only by a validator other than whoever added the signer.
const (
	AuthorityNotChecked = "NOT_CHECKED"
	AuthorityValidated  = "VALIDATED"
	AuthorityRejected   = "REJECTED"
)

// Certificate validation states. NOT_CHECKED is the absence of any record.
const (
	CertNotChecked = "NOT_CHECKED"
	CertValid      = "VALID"
	CertExpired    = "EXPIRED"
	CertRevoked    = "REVOKED"
	CertUnknown    = "UNKNOWN"

	CertActionReview = "REVIEW"
	CertActionBlock  = "BLOCK"
)

// Artifact verification outcomes.
const (
	VerifyVerified       = "VERIFIED"
	VerifyHashMismatch   = "HASH_MISMATCH"
	VerifyReviewRequired = "REVIEW_REQUIRED"
	VerifyBlocked        = "BLOCKED"
)

var (
	ErrEnvelopeNotSendable       = errors.New("envelope is not PENDING and cannot be sent")
	ErrEnvelopeNotVoidable       = errors.New("envelope is in a terminal state and cannot be voided")
	ErrEnvelopeNotRefreshable    = errors.New("envelope has no provider-held state to refresh")
	ErrUnresolvedUnknownOutcome  = errors.New("a provider outcome on this envelope is UNKNOWN and must be resolved on the original envelope before anything is re-sent or replaced")
	ErrNoUnknownOutcome          = errors.New("envelope has no UNKNOWN provider outcome to resolve")
	ErrSignerSetLocked           = errors.New("the signer set is bound to a sent envelope and cannot change; void it and create a replacement")
	ErrSignerAuthorityNotValidated = errors.New("every signer, including the primary signer added as a participant, needs validated signing authority before the envelope is sent")
	ErrSignerAuthorityRejected   = errors.New("a signer's authority was rejected; the envelope cannot be sent")
	ErrWitnessRequired           = errors.New("the signature profile requires a witness and none is on the envelope")
	ErrDocumentDigestRequired    = errors.New("document_hash is required to send: the envelope must bind to the exact approved document digest")
	ErrAuthorityValidatorSameAs  = errors.New("signer authority must be validated by someone other than the person who added the signer")
	ErrAuthorityAlreadyDecided   = errors.New("signer authority has already been decided")
	ErrNoCompletionEvidence      = errors.New("no completion evidence is sealed for this envelope")
	ErrCertificateBlocksEvidence = errors.New("the latest certificate validation is expired or revoked and the signature profile blocks on that")
	ErrEvidenceRefRequired       = errors.New("evidence_ref is required")
	ErrInvalidCertificateStatus  = errors.New("invalid certificate status")
	ErrInvalidAuthorityOutcome   = errors.New("outcome must be VALIDATED or REJECTED")
	ErrInvalidCertificateAction  = errors.New("invalid certificate_failure_action")
)

// SignerSetDigest is the sha256 (lower-case hex) over the sorted, normalised signer
// set: the envelope's primary signer plus every participant. It is what the
// envelope binds to at send; any later change to the set changes the digest.
func SignerSetDigest(primaryEmail string, participants []Participant) string {
	lines := []string{"SIGNER|" + strings.ToLower(strings.TrimSpace(primaryEmail))}
	for _, p := range participants {
		lines = append(lines, string(p.Role)+"|"+strings.ToLower(strings.TrimSpace(p.Email)))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// EnvelopeGovernance is the LEG-08 state of an envelope that the base envelope
// document does not carry.
type EnvelopeGovernance struct {
	EnvelopeID              string     `json:"envelope_id"`
	Status                  string     `json:"status"`
	SignerSetDigest         string     `json:"signer_set_digest,omitempty"`
	SignerSetBoundAt        *time.Time `json:"signer_set_bound_at,omitempty"`
	ApprovalCheck           string     `json:"approval_check"`
	ApprovalDetail          string     `json:"approval_detail,omitempty"`
	ApprovedContractVersion *int       `json:"approved_contract_version,omitempty"`
	InvalidatedAt           *time.Time `json:"invalidated_at,omitempty"`
	InvalidationReason      string     `json:"invalidation_reason,omitempty"`
	VoidReason              string     `json:"void_reason,omitempty"`
	StatusBeforeUnknown     string     `json:"status_before_unknown,omitempty"`
	// CertificateFailureAction comes from the bound profile; empty with no profile.
	CertificateFailureAction string `json:"certificate_failure_action,omitempty"`
	// UnresolvedUnknownAttempts counts provider attempts still UNKNOWN.
	UnresolvedUnknownAttempts int `json:"unresolved_unknown_attempts"`
}

// ApprovalCheck is the outcome of asking the owning domain whether the document
// version is approved. It is recorded on the envelope.
type ApprovalCheck struct {
	Status  string
	Detail  string
	Version *int
}

type EnvelopeAuditEvent struct {
	AuditID    string                 `json:"audit_id"`
	EnvelopeID string                 `json:"envelope_id"`
	EventType  string                 `json:"event_type"`
	ActorID    string                 `json:"actor_id"`
	Detail     map[string]interface{} `json:"detail"`
	OccurredAt time.Time              `json:"occurred_at"`
}

type CertificateValidation struct {
	ValidationID   string     `json:"validation_id"`
	EnvelopeID     string     `json:"envelope_id"`
	Status         string     `json:"status"`
	CertificateRef string     `json:"certificate_ref"`
	ValidFrom      *time.Time `json:"valid_from,omitempty"`
	ValidTo        *time.Time `json:"valid_to,omitempty"`
	EvidenceRef    string     `json:"evidence_ref"`
	Source         string     `json:"source"`
	RecordedBy     string     `json:"recorded_by"`
	RecordedAt     time.Time  `json:"recorded_at"`
}

type RecordCertificateValidationRequest struct {
	Status         string     `json:"status"`
	CertificateRef string     `json:"certificate_ref"`
	ValidFrom      *time.Time `json:"valid_from"`
	ValidTo        *time.Time `json:"valid_to"`
	EvidenceRef    string     `json:"evidence_ref"`
	Source         string     `json:"source"`
}

// CertificateValidationView is what GetCertificateValidation returns: the latest
// record, or NOT_CHECKED when none exists, plus what the profile does about a failure.
type CertificateValidationView struct {
	EnvelopeID    string                 `json:"envelope_id"`
	Status        string                 `json:"status"`
	FailureAction string                 `json:"failure_action,omitempty"`
	Latest        *CertificateValidation `json:"latest,omitempty"`
	// Effect is BLOCK, REVIEW or NONE: what the status means for the envelope under its profile.
	Effect string `json:"effect"`
}

type ArtifactVerification struct {
	VerificationID    string    `json:"verification_id"`
	EnvelopeID        string    `json:"envelope_id"`
	SuppliedHash      string    `json:"supplied_hash"`
	SealedHash        string    `json:"sealed_hash"`
	HashResult        string    `json:"hash_result"`
	CertificateStatus string    `json:"certificate_status"`
	Outcome           string    `json:"outcome"`
	VerifiedBy        string    `json:"verified_by"`
	VerifiedAt        time.Time `json:"verified_at"`
}

// SignedArtifactView is GetSignedArtifact: the sealed metadata and what has been
// checked about it. The artifact bytes stay in document-vault.
type SignedArtifactView struct {
	EnvelopeID         string                     `json:"envelope_id"`
	Evidence           *CompletionEvidence        `json:"evidence"`
	Certificate        *CertificateValidationView `json:"certificate"`
	LatestVerification *ArtifactVerification      `json:"latest_verification,omitempty"`
}

type SignerStatusView struct {
	EnvelopeID         string        `json:"envelope_id"`
	EnvelopeStatus     string        `json:"envelope_status"`
	PrimarySigner      string        `json:"primary_signer_email"`
	SignerSetDigest    string        `json:"signer_set_digest,omitempty"`
	Participants       []Participant `json:"participants"`
	Total              int           `json:"total"`
	Signed             int           `json:"signed"`
	Declined           int           `json:"declined"`
	Pending            int           `json:"pending"`
	AuthorityUnchecked int           `json:"authority_unchecked"`
}

// IntegrityResult reports whether a sent envelope still matches what it was bound to.
type IntegrityResult struct {
	EnvelopeID string   `json:"envelope_id"`
	Result     string   `json:"result"` // INTACT | INVALIDATED | NOT_BOUND | NOT_APPLICABLE
	Reasons    []string `json:"reasons,omitempty"`
	Status     string   `json:"status"`
	// ProviderVoidRequired is true when the provider still holds the envelope: this
	// service invalidated its own record but did not and cannot assert the provider voided it.
	ProviderVoidRequired bool `json:"provider_void_required"`
}

// SendPlan is what BeginAttempt hands back: the envelope as it stands and the
// attempt that was recorded before the provider is called.
type SendPlan struct {
	Envelope           *SignatureEnvelope
	AttemptID          string
	Action             ProviderAttemptAction
	SignerSetDigest    string
	Participants       []Participant
	AuthorityUnchecked int
	LocalOnly          bool // void of an envelope the provider never received
}

// AttemptResult is what the provider call produced.
type AttemptResult struct {
	Outcome        ProviderAttemptOutcome
	ExternalRef    string
	ErrorDetail    string
	ProviderStatus string // CHECK_STATUS: the provider's own status for the envelope
	Signers        []SignerObservation
	Reason         string
}

type SignerObservation struct {
	Email string
	State string // VIEWED | SIGNED | DECLINED
}

type ResolveUnknownRequest struct {
	AttemptID           string `json:"attempt_id"`
	Outcome             string `json:"outcome"`
	ProviderResponseRef string `json:"provider_response_ref"`
	ExternalRef         string `json:"external_ref"`
}

type ValidateAuthorityRequest struct {
	Outcome     string `json:"outcome"`
	EvidenceRef string `json:"evidence_ref"`
}

type VoidEnvelopeRequest struct {
	Reason string `json:"reason"`
}

type VerifyArtifactRequest struct {
	ArtifactHash string `json:"artifact_hash"`
}

type IntegrityCheckRequest struct {
	// DocumentHash, if given, is the digest of the document as it stands now.
	DocumentHash string `json:"document_hash"`
}

var (
	ErrUnrecognisedProviderStatus = errors.New("provider reported a status this service does not recognise")
	ErrExternalRefRequired        = errors.New("external_ref is required to resolve a SEND as succeeded")
)
