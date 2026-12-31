package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// LEG-01 Corporate Record.
//
// The record book of a legal entity: constitutional documents, registry particulars, certificates, filing artifacts
// and record-book entries. It does not own the entity's identity (ORG-03 does), so nothing here is written back to
// ORG and the particulars are marked unverified. A registry's acceptance or rejection is recorded as its own fact
// and never sets the legal effective date, which is supplied. A record's content is never edited: it is superseded.

var (
	ErrRecordNotFound    = errors.New("corporate record not found")
	ErrRecordWrongStatus = errors.New("corporate record is not in a status that allows this step")
	// ErrRecordSeriesBusy means another version of the same series is already in force.
	ErrRecordSeriesBusy = errors.New("another record in this series is already in force; supersede it instead")
	ErrRecordSeries     = errors.New("the successor must be of the same legal entity, type and series")
	ErrRecordDate       = errors.New("effective date is not after the record being superseded")
	ErrRecordFiling     = errors.New("this record's filing state does not allow that")
)

type RecordType string

const (
	RecordRegistryParticulars RecordType = "REGISTRY_PARTICULARS"
	RecordConstitutional      RecordType = "CONSTITUTIONAL_DOCUMENT"
	RecordCertificate         RecordType = "CERTIFICATE"
	RecordFilingArtifact      RecordType = "FILING_ARTIFACT"
	RecordBookEntry           RecordType = "RECORD_BOOK_ENTRY"
)

func (t RecordType) Valid() bool {
	switch t {
	case RecordRegistryParticulars, RecordConstitutional, RecordCertificate, RecordFilingArtifact, RecordBookEntry:
		return true
	}
	return false
}

// Material records are the constitutional ones: no self-approval, and no self-effecting.
func (t RecordType) Material() bool {
	return t == RecordRegistryParticulars || t == RecordConstitutional
}

type RecordStatus string

const (
	RecordDraft      RecordStatus = "DRAFT"
	RecordApproved   RecordStatus = "APPROVED"
	RecordFiled      RecordStatus = "FILED"
	RecordAccepted   RecordStatus = "ACCEPTED"
	RecordRejected   RecordStatus = "REJECTED"
	RecordEffective  RecordStatus = "EFFECTIVE"
	RecordSuperseded RecordStatus = "SUPERSEDED"
	RecordWithdrawn  RecordStatus = "WITHDRAWN"
	RecordArchived   RecordStatus = "ARCHIVED"
)

// Filing outcomes and kinds.
const (
	FilingSubmission      = "SUBMISSION"
	FilingAcknowledgement = "ACKNOWLEDGEMENT"
	FilingSubmitted       = "SUBMITTED"
	// FilingPending is a submission whose outcome is unknown, such as a timeout. It is not a failure.
	FilingPending  = "PENDING"
	FilingAccepted = "ACCEPTED"
	FilingRejected = "REJECTED"
)

type CorporateRecord struct {
	RecordID             string                 `json:"record_id"`
	TenantID             string                 `json:"tenant_id"`
	LegalEntityID        string                 `json:"legal_entity_id"`
	RecordType           RecordType             `json:"record_type"`
	SeriesKey            string                 `json:"series_key"`
	Title                string                 `json:"title"`
	Particulars          map[string]interface{} `json:"particulars,omitempty"`
	DocumentRef          string                 `json:"document_ref"`
	DigestSHA256         string                 `json:"digest_sha256,omitempty"`
	ParentRecord         string                 `json:"parent_record_id,omitempty"`
	ResolutionID         string                 `json:"resolution_id,omitempty"`
	FilingRequired       bool                   `json:"filing_required"`
	Status               RecordStatus           `json:"status"`
	EffectiveFrom        string                 `json:"effective_from,omitempty"`
	EffectiveTo          string                 `json:"effective_to,omitempty"`
	Supersedes           string                 `json:"supersedes_record_id,omitempty"`
	SupersededBy         string                 `json:"superseded_by_record_id,omitempty"`
	WithdrawnReason      string                 `json:"withdrawn_reason,omitempty"`
	CreatedBy            string                 `json:"created_by"`
	ApprovedBy           string                 `json:"approved_by,omitempty"`
	ApprovedAt           *time.Time             `json:"approved_at,omitempty"`
	EffectiveRecordedAt  *time.Time             `json:"effective_recorded_at,omitempty"`
	SupersededRecordedAt *time.Time             `json:"superseded_recorded_at,omitempty"`
	CreatedAt            time.Time              `json:"created_at"`
	UpdatedAt            time.Time              `json:"updated_at"`
	// RowVersion counts the changes the record has been through; send it back as expected_version.
	RowVersion int64 `json:"row_version"`
	// What was checked, and against whom. The entity identity belongs to ORG-03 and is not verified here
	// (UNVERIFIED). document_check is the latest answer of document-vault-svc and legal_hold the latest of
	// retention-registry-svc, each NOT_CHECKED (with its reason) until a check has been made, and never inferred.
	EntityIdentity     string     `json:"entity_identity"`
	DocumentCheck      string     `json:"document_check"`
	DocumentReason     string     `json:"document_check_reason,omitempty"`
	DocumentCheckedAt  *time.Time `json:"document_checked_at,omitempty"`
	LegalHold          string     `json:"legal_hold"`
	LegalHoldReason    string     `json:"legal_hold_reason,omitempty"`
	LegalHoldCheckedAt *time.Time `json:"legal_hold_checked_at,omitempty"`
}

// Mark fills the unverified-input markers a record is born with; the document and legal-hold checks replace theirs when
// one has been made (see ApplyChecks).
func (r *CorporateRecord) Mark() {
	r.EntityIdentity, r.DocumentCheck, r.LegalHold = "UNVERIFIED", CheckNotChecked, CheckNotChecked
}

// CheckSummary is the latest answer of one kind of check, as the store reads it.
type CheckSummary struct {
	Result    string    `json:"result"`
	Reason    string    `json:"reason"`
	CheckedAt time.Time `json:"checked_at"`
}

// ApplyChecks sets the document and legal-hold markers from the latest recorded checks (nil = none made yet).
func (r *CorporateRecord) ApplyChecks(document, hold *CheckSummary) {
	if document != nil {
		r.DocumentCheck, r.DocumentReason, r.DocumentCheckedAt = document.Result, document.Reason, &document.CheckedAt
	}
	if hold != nil {
		r.LegalHold, r.LegalHoldReason, r.LegalHoldCheckedAt = hold.Result, hold.Reason, &hold.CheckedAt
	}
}

type RecordEvent struct {
	EventID    string                 `json:"event_id"`
	RecordID   string                 `json:"record_id"`
	EventType  string                 `json:"event_type"`
	ActorID    string                 `json:"actor_id"`
	Detail     map[string]interface{} `json:"detail"`
	OccurredAt time.Time              `json:"occurred_at"`
}

type RecordFiling struct {
	FilingID        string    `json:"filing_id"`
	RecordID        string    `json:"record_id"`
	Kind            string    `json:"kind"`
	Outcome         string    `json:"outcome"`
	RegistryRef     string    `json:"registry_ref,omitempty"`
	OccurredOn      string    `json:"occurred_on"`
	Reason          string    `json:"reason,omitempty"`
	AnswersFilingID string    `json:"answers_filing_id,omitempty"`
	RecordedBy      string    `json:"recorded_by"`
	RecordedAt      time.Time `json:"recorded_at"`
}

// RecordDetail is one record with its history and filings.
type RecordDetail struct {
	Record  CorporateRecord `json:"record"`
	Events  []RecordEvent   `json:"events"`
	Filings []RecordFiling  `json:"filings"`
	// Checks is every check that was run against the record, oldest first: what was asked and what the owning service said.
	Checks []RecordCheck `json:"checks"`
	// RegistryAdapter says no registry adapter is connected: filings are recorded receipts, not verified.
	RegistryAdapter string `json:"registry_adapter"`
}

// DigestCheck is the result of comparing a supplied digest with the stored one. The document itself is never read.
type DigestCheck struct {
	RecordID string `json:"record_id"`
	Result   string `json:"result"` // MATCH, MISMATCH or NO_DIGEST_STORED
	// DocumentCheck is the vault comparison made now: VERIFIED, MISMATCH, NOT_FOUND or NOT_CHECKED (with the reason).
	DocumentCheck       string `json:"document_check"`
	DocumentCheckReason string `json:"document_check_reason,omitempty"`
	VaultContentHash    string `json:"vault_content_hash,omitempty"`
	StoredDigest        string `json:"stored_digest,omitempty"`
	SuppliedDigest      string `json:"supplied_digest"`
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Registry particulars the record may carry. registered_name and registration_number are required.
var particularKeys = []string{"registered_name", "registration_number", "incorporation_date", "registered_address",
	"fiscal_year_end", "share_capital_ref"}

type CreateRecordRequest struct {
	LegalEntityID  string                 `json:"legal_entity_id"`
	RecordType     RecordType             `json:"record_type"`
	SeriesKey      string                 `json:"series_key,omitempty"`
	Title          string                 `json:"title"`
	Particulars    map[string]interface{} `json:"particulars,omitempty"`
	DocumentRef    string                 `json:"document_ref"`
	DigestSHA256   string                 `json:"digest_sha256,omitempty"`
	ParentRecordID string                 `json:"parent_record_id,omitempty"`
	ResolutionID   string                 `json:"resolution_id,omitempty"`
	FilingRequired bool                   `json:"filing_required,omitempty"`
}

func (r *CreateRecordRequest) Validate() error {
	r.Title = strings.TrimSpace(r.Title)
	r.DocumentRef = strings.TrimSpace(r.DocumentRef)
	r.SeriesKey = strings.TrimSpace(r.SeriesKey)
	r.DigestSHA256 = strings.ToLower(strings.TrimSpace(r.DigestSHA256))
	switch {
	case r.LegalEntityID == "":
		return errors.New("legal_entity_id is required")
	case !r.RecordType.Valid():
		return errors.New("record_type must be REGISTRY_PARTICULARS, CONSTITUTIONAL_DOCUMENT, CERTIFICATE, FILING_ARTIFACT or RECORD_BOOK_ENTRY")
	case r.Title == "" || len(r.Title) > 200:
		return errors.New("title is required (at most 200 characters)")
	case r.DocumentRef == "":
		return errors.New("document_ref is required: a record is kept with its evidence")
	case r.DigestSHA256 != "" && !sha256Hex.MatchString(r.DigestSHA256):
		return errors.New("digest_sha256 must be 64 hex characters")
	case r.RecordType == RecordCertificate && r.ParentRecordID == "":
		return errors.New("parent_record_id is required for a certificate: it certifies a record")
	case r.RecordType == RecordConstitutional && r.SeriesKey == "":
		return errors.New("series_key is required for a constitutional document (for example articles)")
	}
	if r.RecordType == RecordRegistryParticulars {
		r.SeriesKey = "registry-particulars"
		for _, k := range []string{"registered_name", "registration_number"} {
			if v, _ := r.Particulars[k].(string); strings.TrimSpace(v) == "" {
				return errors.New("particulars." + k + " is required")
			}
		}
		for _, k := range []string{"incorporation_date"} {
			if v, _ := r.Particulars[k].(string); v != "" && !validDate(v) {
				return errors.New("particulars." + k + " must be a date (YYYY-MM-DD)")
			}
		}
		clean := map[string]interface{}{}
		for _, k := range particularKeys {
			if v, ok := r.Particulars[k].(string); ok && strings.TrimSpace(v) != "" {
				clean[k] = strings.TrimSpace(v)
			}
		}
		if len(clean) != len(r.Particulars) {
			return errors.New("particulars may only hold registered_name, registration_number, incorporation_date, registered_address, fiscal_year_end and share_capital_ref, as text")
		}
		r.Particulars = clean
	} else if len(r.Particulars) > 0 {
		return errors.New("particulars are only for REGISTRY_PARTICULARS records")
	}
	return nil
}

type FileRecordRequest struct {
	// Outcome is SUBMITTED, or PENDING when the registry did not answer (a timeout) and the result is unknown.
	Outcome     string `json:"outcome"`
	RegistryRef string `json:"registry_ref,omitempty"`
	SubmittedOn string `json:"submitted_on"`
	Reason      string `json:"reason,omitempty"`
}

func (r *FileRecordRequest) Validate() error {
	r.RegistryRef = strings.TrimSpace(r.RegistryRef)
	if r.Outcome == "" {
		r.Outcome = FilingSubmitted
	}
	switch {
	case r.Outcome != FilingSubmitted && r.Outcome != FilingPending:
		return errors.New("outcome must be SUBMITTED or PENDING")
	case !validDate(r.SubmittedOn):
		return errors.New("submitted_on must be a date (YYYY-MM-DD)")
	case r.Outcome == FilingPending && strings.TrimSpace(r.Reason) == "":
		return errors.New("reason is required for a PENDING submission (for example, the registry timed out)")
	}
	return nil
}

type AcknowledgeRecordRequest struct {
	Outcome     string `json:"outcome"` // ACCEPTED or REJECTED
	RegistryRef string `json:"registry_ref"`
	DecidedOn   string `json:"decided_on"`
	Reason      string `json:"reason,omitempty"`
}

func (r *AcknowledgeRecordRequest) Validate() error {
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

type MakeEffectiveRequest struct {
	EffectiveFrom string `json:"effective_from"`
}

func (r *MakeEffectiveRequest) Validate() error {
	if !validDate(r.EffectiveFrom) {
		return errors.New("effective_from must be a date (YYYY-MM-DD)")
	}
	return nil
}

type SupersedeRecordRequest struct {
	SuccessorRecordID string `json:"successor_record_id"`
	EffectiveFrom     string `json:"effective_from"`
}

func (r *SupersedeRecordRequest) Validate() error {
	if r.SuccessorRecordID == "" {
		return errors.New("successor_record_id is required")
	}
	if !validDate(r.EffectiveFrom) {
		return errors.New("effective_from must be a date (YYYY-MM-DD)")
	}
	return nil
}

type WithdrawRecordRequest struct {
	Reason string `json:"reason"`
}

func (r *WithdrawRecordRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	return nil
}

type RecordFilter struct {
	LegalEntityID string
	RecordType    string
	SeriesKey     string
	Status        string
}
