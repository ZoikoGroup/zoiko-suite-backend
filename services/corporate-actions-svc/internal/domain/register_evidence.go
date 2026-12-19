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
	ErrShareFilingOpen       = errors.New("a filing for this change is already awaiting the registry's answer, its outcome is unknown and must be resolved first, or it was accepted")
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
	// LinkStatus is the link's standing, derived from its append-only state events: ACTIVE, SUPERSEDED or DISPUTED
	// (RESTRICTED links are not returned by normal reads). LinkVersion is what expected_version means on the
	// supersede and restrict commands. A link that is not ACTIVE is kept as recorded but is not actively relied upon.
	LinkStatus             string `json:"link_status"`
	LinkVersion            int64  `json:"link_version"`
	ActivelyRelied         bool   `json:"actively_relied_upon"`
	SupersededByEvidenceID string `json:"superseded_by_evidence_id,omitempty"`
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

	// Subject identities behind the row: who the recorder says they acted for, and who prepared the filing.
	OnBehalfOf string `json:"on_behalf_of,omitempty"`
	PreparedBy string `json:"prepared_by,omitempty"`
	// FormCode and DueDate come from rule / pack data supplied by the caller with RulePackRef; this service neither
	// defaults nor computes them. RuleCheck is NOT_CHECKED when none was supplied and UNVERIFIED when one was
	// (this service does not check it against the rule pack).
	FormCode    string `json:"form_code,omitempty"`
	DueDate     string `json:"due_date,omitempty"`
	RulePackRef string `json:"rule_pack_ref,omitempty"`
	RuleCheck   string `json:"rule_check,omitempty"`
	// The manual-acknowledgement record, on an ACKNOWLEDGEMENT row.
	ReviewID           string     `json:"review_id,omitempty"`
	ReviewedBy         string     `json:"reviewed_by,omitempty"`
	AuthorityReference string     `json:"authority_reference,omitempty"`
	ReceivedAt         *time.Time `json:"received_at,omitempty"`
	DocumentHash       string     `json:"document_hash,omitempty"`
	SourceArtifactRef  string     `json:"source_artifact_ref,omitempty"`
	// Stage and ExternalStatus are derived on read from the whole history (DescribeFilings); never stored.
	Stage          string `json:"stage,omitempty"`
	ExternalStatus string `json:"external_status,omitempty"`
}

type SubmitShareFilingRequest struct {
	// Outcome is SUBMITTED, or PENDING when the registry did not answer (a timeout) and the result is unknown.
	Outcome     string `json:"outcome,omitempty"`
	RegistryRef string `json:"registry_ref,omitempty"`
	SubmittedOn string `json:"submitted_on"`
	Reason      string `json:"reason,omitempty"`
	// PreparedBy is the person who prepared the filing, when that is not the person submitting it.
	PreparedBy string `json:"prepared_by,omitempty"`
	// FormCode and DueDate are accepted only with the rule pack they come from (RulePackRef).
	FormCode    string `json:"form_code,omitempty"`
	DueDate     string `json:"due_date,omitempty"`
	RulePackRef string `json:"rule_pack_ref,omitempty"`

	// ActingFor is the subject the submitter says they act for. Set from the request header, never from the body.
	ActingFor string `json:"-"`
}

func (r *SubmitShareFilingRequest) Validate() error {
	r.RegistryRef = strings.TrimSpace(r.RegistryRef)
	r.Reason = strings.TrimSpace(r.Reason)
	r.PreparedBy, r.FormCode = strings.TrimSpace(r.PreparedBy), strings.TrimSpace(r.FormCode)
	r.DueDate, r.RulePackRef = strings.TrimSpace(r.DueDate), strings.TrimSpace(r.RulePackRef)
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
	case (r.FormCode != "" || r.DueDate != "") && r.RulePackRef == "":
		return errors.New("form_code and due_date come from rule / pack data: rule_pack_ref is required with them")
	case r.DueDate != "" && !validDate(r.DueDate):
		return errors.New("due_date must be a date (YYYY-MM-DD)")
	}
	return nil
}

// AcknowledgeShareFilingRequest is the caller's record of the registry's answer. It is not checked against a registry.
//
// It is a manual attestation: it names the second-person review (ReviewID) that verified the source artifact and
// repeats what that review verified, which must match it exactly. Only a human can make it: a registry callback
// records transport evidence and can never stand in for it.
type AcknowledgeShareFilingRequest struct {
	Outcome     string `json:"outcome"` // ACCEPTED or REJECTED
	RegistryRef string `json:"registry_ref"`
	DecidedOn   string `json:"decided_on"`
	Reason      string `json:"reason,omitempty"`

	ReviewID           string `json:"review_id"`
	SubmissionID       string `json:"submission_id"`
	Scope              string `json:"scope"`
	AuthorityReference string `json:"authority_reference"`
	ReceivedAt         string `json:"received_at"`
	DocumentHash       string `json:"document_hash"`
	SourceArtifactRef  string `json:"source_artifact_ref"`

	// ActingFor is the subject the attestor says they act for. Set from the request header, never from the body.
	ActingFor string `json:"-"`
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
	r.ReviewID = strings.TrimSpace(r.ReviewID)
	if r.ReviewID == "" {
		return errors.New("review_id is required (the second-person review of the source artifact)")
	}
	return validateAttestationFields(&r.SubmissionID, &r.Scope, &r.AuthorityReference, &r.ReceivedAt, &r.DocumentHash, &r.SourceArtifactRef)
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
	// ActiveEvidenceCount is the evidence links still actively relied upon: not superseded or disputed (restricted
	// links are in neither count).
	ActiveEvidenceCount int `json:"active_evidence_count"`
	FilingCount         int `json:"filing_count"`
	// HolderIdentity is always UNVERIFIED: holder ids are carried as given.
	HolderIdentity string `json:"holder_identity"`
}
