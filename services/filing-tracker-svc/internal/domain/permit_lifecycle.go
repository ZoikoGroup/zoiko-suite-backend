package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// LEG-10 permit lifecycle (round-2 directive Q1).
//
// Permit records are distinct from statutory filing records. The status of a permit and the axes beside it
// (AUTHORITY_CONFLICT, evidence verification, a pending renewal) are separate: the legal effect of a grant, a
// suspension or an expiry is the authority's, carried here as evidence, not a universal state machine. An internal
// approval never stands in for an authority act: it authorises the register to RECORD a change that rests on evidence.

var (
	ErrPermitAuthorityConflict  = errors.New("the permit has an open authority conflict: the contested facts must be resolved by Legal before this step")
	ErrPermitRenewalPending     = errors.New("a renewal application is already pending for this permit")
	ErrPermitIndependence       = errors.New("this step needs a different person from the one who made the request or recorded the evidence")
	ErrPermitChangeNotFound     = errors.New("permit change request not found")
	ErrPermitChangeNotPending   = errors.New("the change request has already been decided")
	ErrPermitChangeDuplicate    = errors.New("a change request of this kind is already pending for the permit")
	ErrPermitConflictNotFound   = errors.New("permit conflict not found")
	ErrPermitBadAcceptedFact    = errors.New("accepted_fact_id must be one of the conflict's two facts")
	ErrPermitConflictResolved   = errors.New("the conflict has already been resolved")
	ErrPermitEvidenceNotFound   = errors.New("permit evidence not found")
	ErrPermitEvidenceNoDigest   = errors.New("evidence with no digest cannot be verified")
	ErrPermitFilingNotFound     = errors.New("filing not found")
	ErrPermitLinkScope          = errors.New("the filing belongs to a different legal entity from the permit")
	ErrPermitLinkExists         = errors.New("the filing is already linked to the permit")
	ErrPermitNotLinked          = errors.New("the filing is not currently linked to the permit")
	ErrPermitCorrectionInvalid  = errors.New("the correction would leave the permit's dates inconsistent")
	ErrPermitMakerCheckerNeeded = errors.New("suspend, revoke and reinstate are maker-checker: raise a change request and have someone else approve it")
)

var digestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidDigest reports whether s is a lower-case hex SHA-256.
func ValidDigest(s string) bool { return digestRe.MatchString(s) }

const PermitRejected PermitStatus = "REJECTED"

// ConflictNone and ConflictAuthority are the values of the conflict axis, which sits beside the status.
const (
	ConflictNone      = "NONE"
	ConflictAuthority = "AUTHORITY_CONFLICT"
)

var permitPrecisions = map[string]bool{"DAY": true, "MONTH": true, "YEAR": true, "UNSTATED": true}

// ValidPrecision reports whether p is a date precision. The empty string means UNSTATED.
func ValidPrecision(p string) bool { return p == "" || permitPrecisions[p] }

// PrecisionOrUnstated returns UNSTATED for an empty precision: a register never claims precision nobody stated.
func PrecisionOrUnstated(p string) string {
	if p == "" {
		return "UNSTATED"
	}
	return p
}

// RejectApplicationRequest records that the authority refused an application. Final; the authority's decision is
// recorded against its evidence.
type RejectApplicationRequest struct {
	Reason         string `json:"reason"`
	DecidedOn      string `json:"decided_on,omitempty"`
	EvidenceRef    string `json:"evidence_ref"`
	EvidenceDigest string `json:"evidence_digest,omitempty"`
}

func (r *RejectApplicationRequest) Validate(today string) error {
	r.Reason, r.EvidenceRef, r.EvidenceDigest = strings.TrimSpace(r.Reason), strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.EvidenceDigest)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: a rejection is the authority's decision and rests on its evidence")
	}
	if r.EvidenceDigest != "" && !ValidDigest(r.EvidenceDigest) {
		return errors.New("evidence_digest must be a lower-case hex SHA-256")
	}
	if r.DecidedOn == "" {
		r.DecidedOn = today
	}
	if !isDate(r.DecidedOn) || r.DecidedOn > today {
		return errors.New("decided_on must be a date (YYYY-MM-DD) not in the future")
	}
	return nil
}

// Change request kinds.
const (
	ChangeSuspend    = "SUSPEND"
	ChangeRevoke     = "REVOKE"
	ChangeReinstate  = "REINSTATE"
	ChangeVariation  = "VARIATION"
	ChangeCorrection = "CORRECTION"
)

// ChangeKindStatuses lists the permit statuses each kind may be requested from.
var ChangeKindStatuses = map[string][]PermitStatus{
	ChangeSuspend:    {PermitActive},
	ChangeRevoke:     {PermitActive, PermitSuspended},
	ChangeReinstate:  {PermitSuspended},
	ChangeVariation:  {PermitActive, PermitSuspended},
	ChangeCorrection: {PermitActive, PermitSuspended},
}

// ChangeApprovalGated reports whether approving a change request of this kind is a containment-gated command (H6): every
// approval except an ENTITY_INITIATED suspension and an ENTITY_INITIATED revocation, both the entity's own protective acts.
//
// Yash decision Q1, 28 Dec 2026 (not yet ratified by seniors): this LOOSENS a control. Approving (the checker step of) an
// ENTITY_INITIATED REVOKE is ungated by containment, exactly like an ENTITY_INITIATED SUSPEND approval, because it is the
// entity withdrawing its own reliance on a permit, a protective act a switch should not stop. Only the approval is ungated:
// raising the request is unchanged, and an AUTHORITY_ORDERED revoke approval, every REINSTATE approval, VARIATION and
// CORRECTION approvals and permit renewal stay gated. Ungated means the containment guard is never consulted, so a
// switch-store outage (503 containment_unavailable) cannot block it either; authentication, authorization
// (PERMIT_CHANGE_APPROVE), maker-checker (approver differs from requester) and audit all still apply.
func ChangeApprovalGated(kind, authorityAction string) bool {
	if authorityAction == "ENTITY_INITIATED" && (kind == ChangeSuspend || kind == ChangeRevoke) {
		return false
	}
	return true
}

// ChangePayload carries the content of a variation or a correction.
type ChangePayload struct {
	// Variation
	NewExpiresOn    string                `json:"new_expires_on,omitempty"`
	ExpiryPrecision string                `json:"expiry_precision,omitempty"`
	AddConditions   []AddConditionRequest `json:"add_conditions,omitempty"`
	AddScope        []AddScopeItemRequest `json:"add_scope,omitempty"`
	// Correction: the authority's evidence shows a recorded fact was wrong. Originals are kept in the request, the
	// history and the event.
	PermitNo           string `json:"permit_no,omitempty"`
	IssuedOn           string `json:"issued_on,omitempty"`
	ValidFrom          string `json:"valid_from,omitempty"`
	ExpiresOn          string `json:"expires_on,omitempty"`
	IssuedPrecision    string `json:"issued_precision,omitempty"`
	ValidFromPrecision string `json:"valid_from_precision,omitempty"`
}

// ChangeRequestInput is the body of a change request.
type ChangeRequestInput struct {
	Kind        string `json:"kind"`
	Reason      string `json:"reason"`
	EffectiveOn string `json:"effective_on,omitempty"`
	// AuthorityAction says whether the change records an act of the authority (AUTHORITY_ORDERED, evidence required)
	// or the entity's own (ENTITY_INITIATED).
	AuthorityAction string        `json:"authority_action"`
	EvidenceRef     string        `json:"evidence_ref,omitempty"`
	EvidenceDigest  string        `json:"evidence_digest,omitempty"`
	Payload         ChangePayload `json:"payload,omitempty"`
}

func (r *ChangeRequestInput) Validate(today string) error {
	r.Kind, r.Reason = strings.ToUpper(strings.TrimSpace(r.Kind)), strings.TrimSpace(r.Reason)
	r.EvidenceRef, r.EvidenceDigest = strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.EvidenceDigest)
	if _, ok := ChangeKindStatuses[r.Kind]; !ok {
		return errors.New("kind must be SUSPEND, REVOKE, REINSTATE, VARIATION or CORRECTION")
	}
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	if r.AuthorityAction != "AUTHORITY_ORDERED" && r.AuthorityAction != "ENTITY_INITIATED" {
		return errors.New("authority_action must be AUTHORITY_ORDERED or ENTITY_INITIATED")
	}
	if (r.AuthorityAction == "AUTHORITY_ORDERED" || r.Kind == ChangeVariation || r.Kind == ChangeCorrection) && r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: an authority act, a variation or a correction is recorded against the authority's evidence, never by internal approval alone")
	}
	if r.EvidenceDigest != "" && !ValidDigest(r.EvidenceDigest) {
		return errors.New("evidence_digest must be a lower-case hex SHA-256")
	}
	if r.EffectiveOn == "" {
		r.EffectiveOn = today
	}
	if !isDate(r.EffectiveOn) {
		return errors.New("effective_on must be a date (YYYY-MM-DD)")
	}
	pl := &r.Payload
	switch r.Kind {
	case ChangeVariation:
		if pl.NewExpiresOn == "" && len(pl.AddConditions) == 0 && len(pl.AddScope) == 0 {
			return errors.New("a variation must change the expiry, add a condition or add scope")
		}
		if pl.NewExpiresOn != "" && !isDate(pl.NewExpiresOn) {
			return errors.New("new_expires_on must be a date (YYYY-MM-DD)")
		}
		if !ValidPrecision(pl.ExpiryPrecision) {
			return errors.New("expiry_precision must be DAY, MONTH or YEAR")
		}
		for i := range pl.AddConditions {
			if err := pl.AddConditions[i].Validate(); err != nil {
				return err
			}
		}
		for i := range pl.AddScope {
			if err := pl.AddScope[i].Validate(); err != nil {
				return err
			}
		}
	case ChangeCorrection:
		pl.PermitNo = strings.TrimSpace(pl.PermitNo)
		if pl.PermitNo == "" && pl.IssuedOn == "" && pl.ValidFrom == "" && pl.ExpiresOn == "" && pl.IssuedPrecision == "" && pl.ValidFromPrecision == "" && pl.ExpiryPrecision == "" {
			return errors.New("a correction must state at least one corrected field")
		}
		for _, d := range []struct{ name, v string }{{"issued_on", pl.IssuedOn}, {"valid_from", pl.ValidFrom}, {"expires_on", pl.ExpiresOn}} {
			if d.v != "" && !isDate(d.v) {
				return errors.New(d.name + " must be a date (YYYY-MM-DD)")
			}
		}
		if !ValidPrecision(pl.IssuedPrecision) || !ValidPrecision(pl.ValidFromPrecision) || !ValidPrecision(pl.ExpiryPrecision) {
			return errors.New("precision must be DAY, MONTH or YEAR")
		}
	default:
		pl.NewExpiresOn, pl.AddConditions, pl.AddScope = "", nil, nil
	}
	return nil
}

// PermitChangeRequest is one maker-checker request and its decision.
type PermitChangeRequest struct {
	RequestID       string        `json:"request_id"`
	PermitID        string        `json:"permit_id"`
	Kind            string        `json:"kind"`
	Status          string        `json:"status"`
	Reason          string        `json:"reason"`
	EffectiveOn     string        `json:"effective_on,omitempty"`
	AuthorityAction string        `json:"authority_action"`
	EvidenceRef     string        `json:"evidence_ref,omitempty"`
	EvidenceDigest  string        `json:"evidence_digest,omitempty"`
	Payload         ChangePayload `json:"payload"`
	// BaseVersion is the permit's row_version when the request was raised. Approval is refused 409 version_conflict
	// if the permit has moved since.
	BaseVersion  int64      `json:"base_version"`
	RequestedBy  string     `json:"requested_by"`
	RequestedAt  time.Time  `json:"requested_at"`
	DecidedBy    string     `json:"decided_by,omitempty"`
	DecidedAt    *time.Time `json:"decided_at,omitempty"`
	DecisionNote string     `json:"decision_note,omitempty"`
}

// ChangeDecision is the checker's decision body.
type ChangeDecision struct {
	Note string `json:"note,omitempty"`
}

// AuthorityFactRequest records what a regulator source states about one permit field.
type AuthorityFactRequest struct {
	Field          string `json:"field"`
	Value          string `json:"value"`
	Source         string `json:"source"`
	EvidenceRef    string `json:"evidence_ref"`
	EvidenceDigest string `json:"evidence_digest,omitempty"`
	ObservedOn     string `json:"observed_on,omitempty"`
}

var factFields = map[string]bool{"PERMIT_NO": true, "ISSUED_ON": true, "VALID_FROM": true, "EXPIRES_ON": true, "STATUS": true}

func (r *AuthorityFactRequest) Validate(today string) error {
	r.Field, r.Value, r.Source = strings.ToUpper(strings.TrimSpace(r.Field)), strings.TrimSpace(r.Value), strings.TrimSpace(r.Source)
	r.EvidenceRef, r.EvidenceDigest = strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.EvidenceDigest)
	switch {
	case !factFields[r.Field]:
		return errors.New("field must be PERMIT_NO, ISSUED_ON, VALID_FROM, EXPIRES_ON or STATUS")
	case r.Value == "" || len(r.Value) > 200:
		return errors.New("value is required (at most 200 characters)")
	case r.Source == "":
		return errors.New("source is required: which regulator source states this")
	case r.EvidenceRef == "":
		return errors.New("evidence_ref is required: an authority fact is recorded against its evidence")
	case r.EvidenceDigest != "" && !ValidDigest(r.EvidenceDigest):
		return errors.New("evidence_digest must be a lower-case hex SHA-256")
	case (r.Field == "ISSUED_ON" || r.Field == "VALID_FROM" || r.Field == "EXPIRES_ON") && !isDate(r.Value):
		return errors.New("value must be a date (YYYY-MM-DD) for a date field")
	case r.ObservedOn != "" && (!isDate(r.ObservedOn) || r.ObservedOn > today):
		return errors.New("observed_on must be a date (YYYY-MM-DD) not in the future")
	}
	return nil
}

type AuthorityFact struct {
	FactID         string    `json:"fact_id"`
	PermitID       string    `json:"permit_id"`
	Field          string    `json:"field"`
	Value          string    `json:"value"`
	Source         string    `json:"source"`
	EvidenceRef    string    `json:"evidence_ref"`
	EvidenceDigest string    `json:"evidence_digest,omitempty"`
	ObservedOn     string    `json:"observed_on,omitempty"`
	RecordedBy     string    `json:"recorded_by"`
	RecordedAt     time.Time `json:"recorded_at"`
}

// PermitConflict is an AUTHORITY_CONFLICT: two facts for the same field disagree. Both facts are kept as recorded.
type PermitConflict struct {
	ConflictID            string        `json:"conflict_id"`
	PermitID              string        `json:"permit_id"`
	Field                 string        `json:"field"`
	FactA                 AuthorityFact `json:"fact_a"`
	FactB                 AuthorityFact `json:"fact_b"`
	Status                string        `json:"status"`
	RoutedTo              string        `json:"routed_to"`
	RaisedBy              string        `json:"raised_by"`
	RaisedAt              time.Time     `json:"raised_at"`
	ResolvedBy            string        `json:"resolved_by,omitempty"`
	ResolvedAt            *time.Time    `json:"resolved_at,omitempty"`
	Resolution            string        `json:"resolution,omitempty"`
	ResolutionEvidenceRef string        `json:"resolution_evidence_ref,omitempty"`
	AcceptedFactID        string        `json:"accepted_fact_id,omitempty"`
}

// ResolveConflictRequest is Legal's resolution. It records a decision and the evidence for it; it does not edit the
// permit (use an authoritative correction for that) and it does not delete either fact.
type ResolveConflictRequest struct {
	Resolution     string `json:"resolution"`
	EvidenceRef    string `json:"evidence_ref"`
	AcceptedFactID string `json:"accepted_fact_id,omitempty"`
}

func (r *ResolveConflictRequest) Validate() error {
	r.Resolution, r.EvidenceRef, r.AcceptedFactID = strings.TrimSpace(r.Resolution), strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.AcceptedFactID)
	if r.Resolution == "" {
		return errors.New("resolution is required")
	}
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: a conflict is resolved against the authority's clarification")
	}
	return nil
}

// VerifyEvidenceRequest is an independent reviewer's decision on one evidence item.
type VerifyEvidenceRequest struct {
	Status string `json:"status"`
	Note   string `json:"note,omitempty"`
}

func (r *VerifyEvidenceRequest) Validate() error {
	r.Status, r.Note = strings.ToUpper(strings.TrimSpace(r.Status)), strings.TrimSpace(r.Note)
	if r.Status != "VERIFIED" && r.Status != "REJECTED" {
		return errors.New("status must be VERIFIED or REJECTED")
	}
	if r.Status == "REJECTED" && r.Note == "" {
		return errors.New("note is required when evidence is rejected")
	}
	return nil
}

type EvidenceVerification struct {
	VerificationID string    `json:"verification_id"`
	PermitID       string    `json:"permit_id"`
	EvidenceID     string    `json:"evidence_id"`
	Status         string    `json:"status"`
	VerifiedBy     string    `json:"verified_by"`
	Note           string    `json:"note,omitempty"`
	VerifiedAt     time.Time `json:"verified_at"`
	// VerifiedBy is the independent verifier. For VERIFIED, VaultObjectVersion and VaultDigest are the immutable vault
	// object version and the digest recomputed from its bytes; CheckResult is VERIFIED only after a constant-time match.
	VaultObjectVersion string `json:"vault_object_version,omitempty"`
	VaultDigest        string `json:"vault_digest,omitempty"`
	CheckResult        string `json:"check_result,omitempty"`
}

// RenewalRecord is one row of the append-only renewal history.
type RenewalRecord struct {
	RenewalID         string    `json:"renewal_id"`
	PermitID          string    `json:"permit_id"`
	Event             string    `json:"event"` // APPLIED or GRANTED
	ApplicationRef    string    `json:"application_ref"`
	OccurredOn        string    `json:"occurred_on"`
	PreviousExpiresOn string    `json:"previous_expires_on,omitempty"`
	NewExpiresOn      string    `json:"new_expires_on,omitempty"`
	EvidenceRef       string    `json:"evidence_ref,omitempty"`
	RecordedBy        string    `json:"recorded_by"`
	RecordedAt        time.Time `json:"recorded_at"`
}

// FilingLinkRequest links a permit to a filing of the same legal entity.
type FilingLinkRequest struct {
	FilingID string `json:"filing_id"`
	Relation string `json:"relation"`
	Reason   string `json:"reason,omitempty"`
}

var linkRelations = map[string]bool{"RENEWAL": true, "REPORTING": true, "CONDITION": true, "OTHER": true}

func (r *FilingLinkRequest) Validate() error {
	r.FilingID, r.Relation, r.Reason = strings.TrimSpace(r.FilingID), strings.ToUpper(strings.TrimSpace(r.Relation)), strings.TrimSpace(r.Reason)
	if r.FilingID == "" {
		return errors.New("filing_id is required")
	}
	if !linkRelations[r.Relation] {
		return errors.New("relation must be RENEWAL, REPORTING, CONDITION or OTHER")
	}
	return nil
}

// UnlinkRequest ends a link; the reason is kept in the lineage.
type UnlinkRequest struct {
	Reason string `json:"reason"`
}

func (r *UnlinkRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	return nil
}

// PermitFilingLink is one version of a permit-to-filing link. The highest link_version for a filing is current.
type PermitFilingLink struct {
	LinkID      string    `json:"link_id"`
	PermitID    string    `json:"permit_id"`
	FilingID    string    `json:"filing_id"`
	LinkVersion int       `json:"link_version"`
	State       string    `json:"state"`
	Relation    string    `json:"relation"`
	Reason      string    `json:"reason,omitempty"`
	RecordedBy  string    `json:"recorded_by"`
	RecordedAt  time.Time `json:"recorded_at"`
}

// GrantEvidenceState is the verification state of one grant-role evidence item.
type GrantEvidenceState struct {
	EvidenceID string
	HasDigest  bool
	// Status is NOT_CHECKED, VERIFIED or REJECTED: the latest independent verification.
	Status string
}

// PermitAssurance says how far the register's own record of a permit can be relied on. It never says the authority
// confirmed anything.
type PermitAssurance struct {
	// EvidenceVerification is VERIFIED only when a grant document with a digest has been independently verified.
	EvidenceVerification string `json:"evidence_verification"`
	// ValidityEstablished is true only for an ACTIVE permit, within its stored expiry date, whose grant evidence is
	// verified and that has no open authority conflict. Unverified evidence never establishes validity.
	ValidityEstablished bool     `json:"validity_established"`
	ValidityGaps        []string `json:"validity_gaps,omitempty"`
	// CertificationBlocked is true while an authority conflict is open: any certification that rests on the permit's
	// facts must not proceed. Open conflicts route to Legal.
	CertificationBlocked bool `json:"certification_blocked"`
	OpenConflicts        int  `json:"open_conflicts"`
}

// ComputeAssurance derives PermitAssurance from the stored permit, its grant evidence and the open conflict count.
func ComputeAssurance(p Permit, grant []GrantEvidenceState, openConflicts int, today string) PermitAssurance {
	a := PermitAssurance{EvidenceVerification: "NOT_CHECKED", OpenConflicts: openConflicts, CertificationBlocked: openConflicts > 0}
	rejected := false
	for _, g := range grant {
		switch {
		case g.Status == "VERIFIED" && g.HasDigest:
			a.EvidenceVerification = "VERIFIED"
		case g.Status == "REJECTED":
			rejected = true
		}
	}
	if a.EvidenceVerification != "VERIFIED" && rejected {
		a.EvidenceVerification = "REJECTED"
	}
	if p.Status != PermitActive {
		a.ValidityGaps = append(a.ValidityGaps, "NOT_ACTIVE")
	}
	if a.EvidenceVerification != "VERIFIED" {
		a.ValidityGaps = append(a.ValidityGaps, "GRANT_EVIDENCE_"+a.EvidenceVerification)
	}
	if openConflicts > 0 {
		a.ValidityGaps = append(a.ValidityGaps, "AUTHORITY_CONFLICT_OPEN")
	}
	if p.ExpiresOn != "" && p.ExpiresOn < today {
		a.ValidityGaps = append(a.ValidityGaps, "PAST_STORED_EXPIRY_DATE")
	}
	a.ValidityEstablished = len(a.ValidityGaps) == 0
	return a
}
