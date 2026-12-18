package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// Evidence attached to register records (LEG-02 / LEG-03) and registry filings linked to share register changes
// (LEG-03). Both are append-only child rows: they never move the record they point at through its lifecycle.

var (
	ErrEvidenceDuplicate     = errors.New("this document is already attached to the record")
	ErrEvidenceSubjectType   = errors.New("unknown evidence subject")
	ErrShareFilingSubject    = errors.New("share filing subject not found")
	ErrShareFilingNotFound   = errors.New("share filing not found")
	ErrShareFilingStatus     = errors.New("the register change is not in a status that can be filed against")
	ErrShareFilingAnswered   = errors.New("this submission has already been answered")
	ErrShareFilingOpen       = errors.New("a filing for this change is already awaiting the registry's answer, or was accepted")
	ErrShareFilingNotASubmit = errors.New("only a submission can be answered")
	// ErrEvidenceDocument is returned when the vault contradicts the document being attached.
	ErrEvidenceDocument = errors.New("the vault contradicts the document being attached")
)

type EvidenceSubject string

const (
	EvidenceSubjectShareClass EvidenceSubject = "SHARE_CLASS"
	EvidenceSubjectShareTxn   EvidenceSubject = "SHARE_TRANSACTION"
	EvidenceSubjectOfficer    EvidenceSubject = "OFFICER_APPOINTMENT"
	EvidenceSubjectBeneficial EvidenceSubject = "BENEFICIAL_OWNER"
)

const (
	evidenceTypeOther          = "OTHER"
	maxEvidenceDescriptionSize = 2000
)

var evidenceTypes = map[string]bool{
	"CONSTITUTIONAL_AUTHORITY": true, "RESOLUTION_EXTRACT": true, "TRANSFER_INSTRUMENT": true, "SHARE_CERTIFICATE": true,
	"CONSIDERATION": true, "CONSENT": true, "ELIGIBILITY": true, "IDENTITY": true, "REGISTRY_RECEIPT": true, evidenceTypeOther: true,
}

var digestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// RegisterEvidence is one document attached to a register record.
type RegisterEvidence struct {
	EvidenceID    string          `json:"evidence_id"`
	TenantID      string          `json:"tenant_id"`
	LegalEntityID string          `json:"legal_entity_id"`
	SubjectType   EvidenceSubject `json:"subject_type"`
	SubjectID     string          `json:"subject_id"`
	EvidenceType  string          `json:"evidence_type"`
	Description   string          `json:"description,omitempty"`
	DocumentRef   string          `json:"document_ref"`
	DigestSHA256  string          `json:"digest_sha256"`
	// DocumentCheck is VERIFIED (document-vault-svc holds the version and its content hash equals the digest) or
	// NOT_CHECKED with DocumentCheckReason. A vault that contradicts the document refuses the attachment.
	DocumentCheck       string    `json:"document_check"`
	DocumentCheckReason string    `json:"document_check_reason,omitempty"`
	RecordedBy          string    `json:"recorded_by"`
	RecordedAt          time.Time `json:"recorded_at"`
}

type AttachEvidenceRequest struct {
	EvidenceType string `json:"evidence_type"`
	Description  string `json:"description,omitempty"`
	DocumentRef  string `json:"document_ref"`
	DigestSHA256 string `json:"digest_sha256"`
}

func (r *AttachEvidenceRequest) Validate() error {
	r.DocumentRef = strings.TrimSpace(r.DocumentRef)
	r.Description = strings.TrimSpace(r.Description)
	r.DigestSHA256 = strings.ToLower(strings.TrimSpace(r.DigestSHA256))
	switch {
	case !evidenceTypes[r.EvidenceType]:
		return errors.New("evidence_type must be one of CONSTITUTIONAL_AUTHORITY, RESOLUTION_EXTRACT, TRANSFER_INSTRUMENT, SHARE_CERTIFICATE, CONSIDERATION, CONSENT, ELIGIBILITY, IDENTITY, REGISTRY_RECEIPT, OTHER")
	case r.DocumentRef == "":
		return errors.New("document_ref is required (the stored document)")
	case !digestRe.MatchString(r.DigestSHA256):
		return errors.New("digest_sha256 is required: 64 hexadecimal characters")
	case len(r.Description) > maxEvidenceDescriptionSize:
		return errors.New("description is too long")
	case r.EvidenceType == evidenceTypeOther && r.Description == "":
		return errors.New("description is required for OTHER evidence")
	}
	return nil
}

// Share register filings.

type ShareFilingSubject string

const (
	ShareFilingSubjectClass ShareFilingSubject = "SHARE_CLASS"
	ShareFilingSubjectTxn   ShareFilingSubject = "SHARE_TRANSACTION"
)

const (
	ShareFilingClassCreation = "SHARE_CLASS_CREATION"
	ShareFilingIssue         = "SHARE_ISSUE"
	ShareFilingTransfer      = "SHARE_TRANSFER"
	ShareFilingCancellation  = "SHARE_CANCELLATION"
)

// ShareFilingTypeFor is the filing a share transaction of this type is filed as.
func ShareFilingTypeFor(t ShareTxnType) string {
	switch t {
	case ShareTxnIssue:
		return ShareFilingIssue
	case ShareTxnTransfer:
		return ShareFilingTransfer
	default:
		return ShareFilingCancellation
	}
}

// ShareFiling is one fact about a registry filing: a submission attempt, or the answer to one.
type ShareFiling struct {
	FilingID        string             `json:"filing_id"`
	TenantID        string             `json:"tenant_id"`
	LegalEntityID   string             `json:"legal_entity_id"`
	SubjectType     ShareFilingSubject `json:"subject_type"`
	SubjectID       string             `json:"subject_id"`
	FilingType      string             `json:"filing_type"`
	Kind            string             `json:"kind"`
	Outcome         string             `json:"outcome"`
	RegistryRef     string             `json:"registry_ref,omitempty"`
	OccurredOn      string             `json:"occurred_on"`
	Reason          string             `json:"reason,omitempty"`
	AnswersFilingID string             `json:"answers_filing_id,omitempty"`
	RecordedBy      string             `json:"recorded_by"`
	RecordedAt      time.Time          `json:"recorded_at"`
}

type SubmitShareFilingRequest struct {
	// Outcome is SUBMITTED, or PENDING when the registry did not answer (a timeout) and the result is unknown.
	Outcome     string `json:"outcome,omitempty"`
	RegistryRef string `json:"registry_ref,omitempty"`
	SubmittedOn string `json:"submitted_on"`
	Reason      string `json:"reason,omitempty"`
}

func (r *SubmitShareFilingRequest) Validate() error {
	r.RegistryRef = strings.TrimSpace(r.RegistryRef)
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Outcome == "" {
		r.Outcome = FilingSubmitted
	}
	switch {
	case r.Outcome != FilingSubmitted && r.Outcome != FilingPending:
		return errors.New("outcome must be SUBMITTED or PENDING")
	case !validDate(r.SubmittedOn):
		return errors.New("submitted_on must be a date (YYYY-MM-DD)")
	case r.Outcome == FilingPending && r.Reason == "":
		return errors.New("reason is required for a PENDING submission (for example, the registry timed out)")
	}
	return nil
}

// AcknowledgeShareFilingRequest is the caller's record of the registry's answer. It is not checked against a registry.
type AcknowledgeShareFilingRequest struct {
	Outcome     string `json:"outcome"` // ACCEPTED or REJECTED
	RegistryRef string `json:"registry_ref"`
	DecidedOn   string `json:"decided_on"`
	Reason      string `json:"reason,omitempty"`
}

func (r *AcknowledgeShareFilingRequest) Validate() error {
	r.RegistryRef = strings.TrimSpace(r.RegistryRef)
	r.Reason = strings.TrimSpace(r.Reason)
	switch {
	case r.Outcome != FilingAccepted && r.Outcome != FilingRejected:
		return errors.New("outcome must be ACCEPTED or REJECTED")
	case r.RegistryRef == "":
		return errors.New("registry_ref is required (the registry's acknowledgement)")
	case !validDate(r.DecidedOn):
		return errors.New("decided_on must be a date (YYYY-MM-DD)")
	case r.Outcome == FilingRejected && r.Reason == "":
		return errors.New("reason is required for a rejection")
	}
	return nil
}

// ShareClassCapital is a share class with what the ledger says about it at a date. Everything but the definition is
// derived from the ledger on each read and never stored.
type ShareClassCapital struct {
	Class          ShareClass `json:"class"`
	AsOf           string     `json:"as_of"`
	IssuedQuantity int64      `json:"issued_quantity"`
	// UnissuedAuthorized is authorized_quantity less issued_quantity: what the constitution still allows to be issued.
	UnissuedAuthorized int64            `json:"unissued_authorized_quantity"`
	HolderCount        int              `json:"holder_count"`
	Holders            []HolderPosition `json:"holders"`
	Reconciled         bool             `json:"reconciled"`
	// Pending counts transactions on the class that have not taken effect and the shares they would move.
	PendingTransactions int   `json:"pending_transactions"`
	PendingQuantity     int64 `json:"pending_quantity"`
	EvidenceCount       int   `json:"evidence_count"`
	FilingCount         int   `json:"filing_count"`
	// HolderIdentity is always UNVERIFIED: holder ids are carried as given.
	HolderIdentity string `json:"holder_identity"`
}
