package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// ZS-LEG-DEC-055 L17 — historical execution evidence.
//
// A contract with no approved signing authority profile stays refused for every execution command. Evidence that an
// instrument was executed in the past (before the platform, outside it) can still be RECORDED, through a separate
// restricted intake: it is stored UNVERIFIED, it never claims valid execution, it never moves the contract's status or
// execution date, and it is quarantined until an independent reviewer releases it as an unverified reference (or rejects
// it). Even a released record is only an unverified reference; no field here can read as "valid execution".
const (
	HistoricalProvenance   = "HISTORICAL_UNVERIFIED"
	HistoricalUnverified   = "UNVERIFIED"
	HistoricalQuarantined  = "QUARANTINED"
	HistoricalReleased     = "RELEASED_UNVERIFIED"
	HistoricalRejected     = "REJECTED"
	HistoricalDecisionRelease = "RELEASE_UNVERIFIED"
	HistoricalDecisionReject  = "REJECT"
	HistoricalNotice       = "historical evidence is UNVERIFIED and is not proof of valid execution; it does not execute the contract or satisfy any execution gate"

	CodeHistoricalEvidenceInvalid   = "historical_evidence_invalid"
	CodeHistoricalEvidenceNotHuman  = "historical_evidence_reviewer_not_canonical_human"
	CodeHistoricalEvidenceSelfReview = "historical_evidence_self_review"
	CodeHistoricalEvidenceFinal     = "historical_evidence_already_reviewed"
)

var ErrHistoricalEvidenceNotFound = errors.New("historical evidence not found")

// HistoricalError is a refusal with a stable code.
type HistoricalError struct {
	Code    string
	Message string
	Status  int
}

func (e *HistoricalError) Error() string { return e.Message }

func historicalErr(status int, code, msg string) *HistoricalError {
	return &HistoricalError{Code: code, Message: msg, Status: status}
}

// NewHistoricalError builds a refusal for the store.
func NewHistoricalError(status int, code, msg string) error { return historicalErr(status, code, msg) }

// HistoricalEvidence is one intake record.
type HistoricalEvidence struct {
	EvidenceID         string     `json:"evidence_id"`
	TenantID           string     `json:"tenant_id"`
	ContractID         string     `json:"contract_id"`
	LegalEntityID      string     `json:"legal_entity_id"`
	SourceReference    string     `json:"source_reference"`
	DocumentRef        string     `json:"document_ref,omitempty"`
	DocumentSHA256     string     `json:"document_sha256,omitempty"`
	DocumentCheck      string     `json:"document_check"`
	ExecutedOnStated   string     `json:"executed_on_stated,omitempty"`
	Description        string     `json:"description"`
	Provenance         string     `json:"provenance"`
	VerificationStatus string     `json:"verification_status"`
	ClaimsValidExecution bool     `json:"claims_valid_execution"`
	QuarantineStatus   string     `json:"quarantine_status"`
	IntakenBy          string     `json:"intaken_by"`
	IntakenAt          time.Time  `json:"intaken_at"`
	ReviewedBy         *string    `json:"reviewed_by,omitempty"`
	ReviewedAt         *time.Time `json:"reviewed_at,omitempty"`
	ReviewNote         *string    `json:"review_note,omitempty"`
	RowVersion         int64      `json:"row_version"`
	Notice             string     `json:"notice"`
}

// IntakeHistoricalEvidenceRequest records evidence of a past execution. Everything is the submitter's statement.
type IntakeHistoricalEvidenceRequest struct {
	// SourceReference says where the evidence came from (free text: an archive, a counterparty, a filing).
	SourceReference string `json:"source_reference"`
	// DocumentRef/DocumentSHA256 optionally name a document-vault version and its content hash.
	DocumentRef      string `json:"document_ref,omitempty"`
	DocumentSHA256   string `json:"document_sha256,omitempty"`
	ExecutedOnStated string `json:"executed_on_stated,omitempty"`
	Description      string `json:"description"`
	SubmittedBy      string `json:"submitted_by,omitempty"`
	// ClaimsValidExecution must be absent or false: this intake can never assert valid execution.
	ClaimsValidExecution bool `json:"claims_valid_execution,omitempty"`
}

var hexSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Validate normalises the request.
func (r *IntakeHistoricalEvidenceRequest) Validate(today string) error {
	r.SourceReference, r.Description = strings.TrimSpace(r.SourceReference), strings.TrimSpace(r.Description)
	r.DocumentRef, r.ExecutedOnStated = strings.TrimSpace(r.DocumentRef), strings.TrimSpace(r.ExecutedOnStated)
	r.DocumentSHA256 = strings.ToLower(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(r.DocumentSHA256)), "sha256:"))
	bad := func(m string) error { return historicalErr(422, CodeHistoricalEvidenceInvalid, m) }
	switch {
	case r.ClaimsValidExecution:
		return bad("historical evidence cannot claim valid execution: it is recorded UNVERIFIED")
	case r.SourceReference == "":
		return bad("source_reference is required: say where the evidence came from")
	case r.Description == "":
		return bad("description is required: say what the evidence shows")
	case r.DocumentSHA256 != "" && !hexSHA.MatchString(r.DocumentSHA256):
		return bad("document_sha256 must be 64 hex characters")
	case r.DocumentSHA256 != "" && r.DocumentRef == "":
		return bad("document_sha256 needs document_ref")
	}
	if r.ExecutedOnStated != "" {
		d, err := time.Parse("2006-01-02", r.ExecutedOnStated)
		if err != nil {
			return bad("executed_on_stated must be YYYY-MM-DD")
		}
		if t, e := time.Parse("2006-01-02", today); e == nil && d.After(t) {
			return bad("executed_on_stated cannot be in the future")
		}
	}
	return nil
}

// ReviewHistoricalEvidenceRequest releases the evidence from quarantine as an unverified reference, or rejects it.
type ReviewHistoricalEvidenceRequest struct {
	Decision   string `json:"decision"`
	Note       string `json:"note"`
	ReviewedBy string `json:"reviewed_by,omitempty"`
}

func (r *ReviewHistoricalEvidenceRequest) Validate() error {
	r.Decision, r.Note = strings.ToUpper(strings.TrimSpace(r.Decision)), strings.TrimSpace(r.Note)
	if r.Decision != HistoricalDecisionRelease && r.Decision != HistoricalDecisionReject {
		return historicalErr(400, CodeHistoricalEvidenceInvalid, "decision must be RELEASE_UNVERIFIED or REJECT")
	}
	if r.Note == "" {
		return historicalErr(400, CodeHistoricalEvidenceInvalid, "note is required")
	}
	return nil
}
