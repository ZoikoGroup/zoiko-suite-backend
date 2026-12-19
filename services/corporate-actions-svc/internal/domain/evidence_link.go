package domain

import (
	"errors"
	"strings"
	"time"
)

// CTO directive Q6: correcting or withdrawing an evidence link without rewriting history.
//
// register_evidence rows are append-only. A link that was attached wrongly is never edited or deleted: the
// incorrect historical reference, its file and its digest stay exactly as recorded. Its standing changes only by
// appending state events:
//
//	SupersedeEvidenceLink  proposed by one person, approved by a second; marks the prior link SUPERSEDED (a
//	                       successor reference is recorded) or DISPUTED (contested, no successor yet). The prior
//	                       link is kept and is no longer actively relied upon.
//	RestrictEvidenceLink   a privacy / security marker for misattached restricted or personal data. The link
//	                       leaves every normal read, search and derivative at once and an event is emitted for the
//	                       privacy / security workflow. This service never deletes: deletion belongs to the
//	                       retention / privacy workflow.
//
// Coordination point with evidence-manifest-svc (not called from here): approving a supersession and restricting a
// link each emit an event carrying manifest_rebuild_required. The consumer rebuilds readiness manifests as NEW
// versions. A manifest that was already certified is not modified, and neither command revalidates a past decision
// or cures incomplete evidence: the successor is evidence from its own recorded date onwards.

var (
	ErrEvidenceLinkNotFound  = errors.New("evidence link not found")
	ErrEvidenceLinkNotActive = errors.New("the evidence link is superseded or restricted and cannot be changed this way")
	ErrSupersessionNotFound  = errors.New("supersession proposal not found")
	ErrSupersessionDecided   = errors.New("this supersession proposal has already been decided")
	ErrSupersessionMismatch  = errors.New("the supersession proposal belongs to a different evidence link")
)

const (
	LinkActive     = "ACTIVE"
	LinkSuperseded = "SUPERSEDED"
	LinkDisputed   = "DISPUTED"
	LinkRestricted = "RESTRICTED"

	SupersessionProposed = "PROPOSED"
	SupersessionApproved = "APPROVED"
)

const maxLinkReasonSize = 2000

// SuccessorEvidence is the replacement document, attached when the supersession is approved.
type SuccessorEvidence struct {
	EvidenceType string `json:"evidence_type"`
	Description  string `json:"description,omitempty"`
	DocumentRef  string `json:"document_ref"`
	DigestSHA256 string `json:"digest_sha256"`
}

// SupersedeEvidenceLinkRequest proposes marking an evidence link SUPERSEDED (Successor required) or DISPUTED.
type SupersedeEvidenceLinkRequest struct {
	Disposition string `json:"disposition"` // SUPERSEDED or DISPUTED
	Reason      string `json:"reason"`
	// EffectiveDate is the date the correction takes effect for reliance; the recorded date is when it was recorded.
	EffectiveDate string `json:"effective_date"`
	// Source says where the correction comes from (who or what identified the error).
	Source    string             `json:"source"`
	Successor *SuccessorEvidence `json:"successor,omitempty"`

	// ActingFor is the subject the proposer says they act for. Set from the request header, never from the body.
	ActingFor string `json:"-"`
}

func (r *SupersedeEvidenceLinkRequest) Validate() error {
	r.Reason, r.Source = strings.TrimSpace(r.Reason), strings.TrimSpace(r.Source)
	switch {
	case r.Disposition != LinkSuperseded && r.Disposition != LinkDisputed:
		return errors.New("disposition must be SUPERSEDED or DISPUTED")
	case r.Reason == "" || len(r.Reason) > maxLinkReasonSize:
		return errors.New("reason is required (and at most 2000 characters)")
	case r.Source == "":
		return errors.New("source is required (where the correction comes from)")
	case !validDate(r.EffectiveDate):
		return errors.New("effective_date must be a date (YYYY-MM-DD)")
	case r.Disposition == LinkSuperseded && r.Successor == nil:
		return errors.New("successor is required to supersede a link: the replacement reference")
	case r.Disposition == LinkDisputed && r.Successor != nil:
		return errors.New("a disputed link has no successor yet: supersede it once the correct reference is known")
	}
	if r.Successor != nil {
		a := AttachEvidenceRequest{EvidenceType: r.Successor.EvidenceType, Description: r.Successor.Description,
			DocumentRef: r.Successor.DocumentRef, DigestSHA256: r.Successor.DigestSHA256}
		if err := a.Validate(); err != nil {
			return errors.New("successor: " + err.Error())
		}
		r.Successor.Description, r.Successor.DocumentRef, r.Successor.DigestSHA256 = a.Description, a.DocumentRef, a.DigestSHA256
	}
	return nil
}

// EvidenceSupersession is a proposal and, once approved, the supersession it became. The prior link's document and
// digest are repeated here as they were recorded, so a reader sees the incorrect reference beside its correction.
type EvidenceSupersession struct {
	SupersessionID string `json:"supersession_id"`
	TenantID       string `json:"tenant_id"`
	LegalEntityID  string `json:"legal_entity_id"`
	EvidenceID     string `json:"evidence_id"`
	Status         string `json:"status"` // PROPOSED or APPROVED
	Disposition    string `json:"disposition"`

	PriorDocumentRef string `json:"prior_document_ref"`
	PriorDigest      string `json:"prior_digest_sha256"`

	Successor           *SuccessorEvidence `json:"successor,omitempty"`
	SuccessorDocCheck   string             `json:"successor_document_check,omitempty"`
	SuccessorEvidenceID string             `json:"successor_evidence_id,omitempty"`

	Reason             string     `json:"reason"`
	Source             string     `json:"source"`
	EffectiveDate      string     `json:"effective_date"`
	CorrelationID      string     `json:"audit_correlation_id,omitempty"`
	ProposedBy         string     `json:"proposed_by"`
	ProposedOnBehalfOf string     `json:"proposed_on_behalf_of,omitempty"`
	ProposedAt         time.Time  `json:"recorded_at"`
	ApprovedBy         string     `json:"approved_by,omitempty"`
	ApprovedAt         *time.Time `json:"approved_at,omitempty"`
	// LinkVersion is the link's version after the supersession (when approved) or when it was proposed.
	LinkVersion int64 `json:"link_version"`
	// ManifestRebuildRequired is true once approved: readiness manifests that cited the link are rebuilt as new
	// versions by their owner. Past certified manifests are not modified and the replacement does not revalidate
	// past decisions.
	ManifestRebuildRequired bool `json:"manifest_rebuild_required"`
}

// RestrictEvidenceLinkRequest marks a link as holding restricted or personal data that should not be there.
type RestrictEvidenceLinkRequest struct {
	RestrictionClass string `json:"restriction_class"` // PERSONAL_DATA, RESTRICTED_DATA or OTHER_SENSITIVE
	Reason           string `json:"reason"`

	ActingFor string `json:"-"`
}

var restrictionClasses = map[string]bool{"PERSONAL_DATA": true, "RESTRICTED_DATA": true, "OTHER_SENSITIVE": true}

func (r *RestrictEvidenceLinkRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	switch {
	case !restrictionClasses[r.RestrictionClass]:
		return errors.New("restriction_class must be PERSONAL_DATA, RESTRICTED_DATA or OTHER_SENSITIVE")
	case r.Reason == "" || len(r.Reason) > maxLinkReasonSize:
		return errors.New("reason is required (and at most 2000 characters); do not repeat the sensitive content in it")
	}
	return nil
}

// EvidenceRestriction is the marker. It deliberately carries no document reference or digest: the event it
// produces goes to the privacy / security workflow and must not spread what it is about.
type EvidenceRestriction struct {
	RestrictionID    string    `json:"restriction_id"`
	TenantID         string    `json:"tenant_id"`
	LegalEntityID    string    `json:"legal_entity_id"`
	EvidenceID       string    `json:"evidence_id"`
	SubjectType      string    `json:"subject_type"`
	SubjectID        string    `json:"subject_id"`
	RestrictionClass string    `json:"restriction_class"`
	Reason           string    `json:"reason"`
	RestrictedBy     string    `json:"restricted_by"`
	RecordedAt       time.Time `json:"recorded_at"`
	LinkVersion      int64     `json:"link_version"`
	// Deletion is not done here: it belongs to the retention / privacy workflow, which acts on the event.
	DeletionPerformed       bool `json:"deletion_performed"`
	ManifestRebuildRequired bool `json:"manifest_rebuild_required"`
}
