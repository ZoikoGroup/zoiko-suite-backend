package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

var (
	ErrEnvelopeNotFound = errors.New("esignature envelope not found")
	ErrInvalidDocumentHash = errors.New("document_hash must be a sha256 digest as 64 hex characters")
	// ErrInvalidEnvelopeTransition is the database state-machine trigger
	// (migration 003) refusing a status change, e.g. SIGNED -> VOIDED.
	ErrInvalidEnvelopeTransition = errors.New("invalid envelope status transition")
)

const (
	ProviderDocuSign  = "DOCUSIGN"
	ProviderAdobeSign = "ADOBE_SIGN"

	EnvelopePending   = "PENDING"
	EnvelopeSent      = "SENT"
	EnvelopeDelivered = "DELIVERED"
	EnvelopeSigned    = "SIGNED"
	EnvelopeVoided    = "VOIDED"
)

type SignatureEnvelope struct {
	EnvelopeID    string    `json:"envelope_id"`
	TenantID      string    `json:"tenant_id"`
	LegalEntityID string    `json:"legal_entity_id"`
	Provider      string    `json:"provider"`
	DocumentTitle string    `json:"document_title"`
	SignerEmail   string    `json:"signer_email"`
	SignerName    string    `json:"signer_name"`
	Status        string    `json:"status"`
	ExternalRef   string    `json:"external_ref,omitempty"`
	// ContractID, DocumentVaultID and DocumentHash bind the envelope to the
	// contract and the document it signs. All optional; opaque to this service.
	ContractID      string `json:"contract_id,omitempty"`
	DocumentVaultID string `json:"document_vault_id,omitempty"`
	DocumentHash    string `json:"document_hash,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	// RowVersion increments on every update; send it back as expected_version for optimistic concurrency.
	RowVersion int64 `json:"row_version"`
}

type CreateEnvelopeRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	Provider      string `json:"provider"`
	DocumentTitle string `json:"document_title"`
	SignerEmail   string `json:"signer_email"`
	SignerName    string `json:"signer_name"`

	ContractID      string `json:"contract_id,omitempty"`
	DocumentVaultID string `json:"document_vault_id,omitempty"`
	DocumentHash    string `json:"document_hash,omitempty"`

	// Draft stores the envelope as PENDING without sending it, so the signer set can
	// be built and validated before the explicit send.
	Draft bool `json:"draft,omitempty"`
}

type UpdateStatusRequest struct {
	Status      string `json:"status"`
	ExternalRef string `json:"external_ref"`
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// NormalizeDocumentHash lower-cases and validates a sha256 hex digest, accepting
// an optional "sha256:" prefix. Empty stays empty.
func NormalizeDocumentHash(s string) (string, error) {
	s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "sha256:")
	if s == "" {
		return "", nil
	}
	if !sha256Hex.MatchString(s) {
		return "", ErrInvalidDocumentHash
	}
	return s, nil
}

// ContractEnvelopeStatus is one envelope's signing state as it bears on a contract.
type ContractEnvelopeStatus struct {
	EnvelopeID string `json:"envelope_id"`
	Provider   string `json:"provider"`
	Status     string `json:"status"`
	// DocumentHash is the hash of the document as sent for signature.
	DocumentHash string `json:"document_hash,omitempty"`
	// EvidenceSealed is true once completion evidence exists for the envelope.
	EvidenceSealed bool `json:"evidence_sealed"`
	// CompletedArtifactHash is the hash of the signed artifact, from the sealed
	// completion evidence.
	CompletedArtifactHash string    `json:"completed_artifact_hash,omitempty"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// ContractSignatureStatus summarises every envelope bound to one contract.
// Completed is true only when an envelope is SIGNED and its completion evidence
// is sealed: a SIGNED status alone is not enough.
type ContractSignatureStatus struct {
	ContractID string                   `json:"contract_id"`
	Completed  bool                     `json:"completed"`
	Envelopes  []ContractEnvelopeStatus `json:"envelopes"`
}
