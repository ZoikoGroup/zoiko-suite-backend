package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-10 Permits and licences register.
//
// The register records the permits an entity needs to operate, who granted each, when it is valid, its renewal,
// its conditions, and any suspension, revocation or surrender. Whether a permit number exists at the authority is
// not checked: AuthorityVerified is always false. Standing on a date (EXPIRED, RENEWAL_PENDING) is derived from
// the dates and never stored.

var (
	ErrPermitNotFound          = errors.New("permit not found")
	ErrPermitWrongStatus       = errors.New("permit is not in a status that allows this step")
	ErrPermitConditionNotFound = errors.New("permit condition not found")
	ErrPermitConditionMet      = errors.New("permit condition is already met")
	ErrPermitConditionWaived   = errors.New("permit condition has already been waived")
	ErrPermitScopeNotFound     = errors.New("permit scope item not found")
	ErrPermitScopeEnded        = errors.New("permit scope item has already ended")
	ErrPermitRenewalNotExtend  = errors.New("a renewal must move the expiry date later")
	ErrPermitNotRenewable      = errors.New("only a granted permit with an expiry date can be renewed")
)

type PermitType string

var permitTypes = map[PermitType]bool{"BUSINESS_LICENCE": true, "OPERATING_PERMIT": true, "ENVIRONMENTAL": true,
	"HEALTH_SAFETY": true, "TAX_REGISTRATION": true, "PROFESSIONAL": true, "DATA_PROTECTION": true, "OTHER": true}

func (t PermitType) Valid() bool { return permitTypes[t] }

type PermitStatus string

const (
	PermitApplied     PermitStatus = "APPLIED"
	PermitActive      PermitStatus = "ACTIVE"
	PermitSuspended   PermitStatus = "SUSPENDED"
	PermitRevoked     PermitStatus = "REVOKED"
	PermitSurrendered PermitStatus = "SURRENDERED"
	// PermitWithdrawn is an application the entity withdrew before the authority decided it. Final, and reachable
	// only from APPLIED: a granted permit that is given up is surrendered.
	PermitWithdrawn PermitStatus = "WITHDRAWN"
	// PermitPending is an application submitted to the authority and awaiting its decision, with the authority's own
	// reference. APPLIED is the application still being prepared.
	PermitPending PermitStatus = "PENDING"
	// PermitExpired is expiry recorded against the authority's evidence. Final. It is the authority's word: an
	// ACTIVE permit past its date is only reported as expired, and says so (ExpiryBasis).
	PermitExpired PermitStatus = "EXPIRED"
)

// Final reports whether no further change to the permit is allowed.
func (s PermitStatus) Final() bool {
	return s == PermitRevoked || s == PermitSurrendered || s == PermitWithdrawn || s == PermitExpired || s == PermitRejected
}

type Permit struct {
	PermitID              string       `json:"permit_id"`
	TenantID              string       `json:"tenant_id"`
	LegalEntityID         string       `json:"legal_entity_id"`
	PermitType            PermitType   `json:"permit_type"`
	Title                 string       `json:"title"`
	Authority             string       `json:"authority"`
	JurisdictionID        string       `json:"jurisdiction_id"`
	JurisdictionCheck     string       `json:"jurisdiction_check"`
	Scope                 string       `json:"scope,omitempty"`
	Status                PermitStatus `json:"status"`
	PermitNo              string       `json:"permit_no,omitempty"`
	AppliedOn             string       `json:"applied_on,omitempty"`
	IssuedOn              string       `json:"issued_on,omitempty"`
	ValidFrom             string       `json:"valid_from,omitempty"`
	ExpiresOn             string       `json:"expires_on,omitempty"`
	RenewalAppliedOn      string       `json:"renewal_applied_on,omitempty"`
	RenewalApplicationRef string       `json:"renewal_application_ref,omitempty"`
	StatusReason          string       `json:"status_reason,omitempty"`
	StatusChangedOn       string       `json:"status_changed_on,omitempty"`
	StatusChangedBy       string       `json:"status_changed_by,omitempty"`
	SubmittedOn           string       `json:"submitted_on,omitempty"`
	SubmissionRef         string       `json:"submission_ref,omitempty"`
	CreatedBy             string       `json:"created_by"`
	CreatedAt             time.Time    `json:"created_at"`
	UpdatedAt             time.Time    `json:"updated_at"`
	// RowVersion is raised by one on every change. Send it back as expected_version (or X-Expected-Version) to have a
	// command refused 409 version_conflict if the permit moved since it was read.
	RowVersion int64 `json:"row_version"`

	// Derived on read, never stored. EffectiveStatus is the stored status, or EXPIRED for an ACTIVE permit past
	// its expiry, or RENEWAL_PENDING for an ACTIVE permit whose renewal has been applied for and has not yet been
	// recorded as granted.
	EffectiveStatus string `json:"effective_status"`
	DaysToExpiry    *int   `json:"days_to_expiry,omitempty"`
	// ExpiryBasis says what an EXPIRED reading rests on: AUTHORITY_EVIDENCE when expiry was recorded against the
	// authority's evidence, DATE_ONLY when it is only the stored expiry date having passed. A calculation is not the
	// authority's decision (spec 12.1), so the two are never presented alike.
	ExpiryBasis string `json:"expiry_basis,omitempty"`
	// ConflictStatus is a separate axis from Status: NONE or AUTHORITY_CONFLICT (two source facts disagree).
	ConflictStatus string `json:"conflict_status"`
	// Precision of the issue, effective and expiry dates as the authority stated them (DAY, MONTH, YEAR or UNSTATED).
	IssuedPrecision    string `json:"issued_precision"`
	ValidFromPrecision string `json:"valid_from_precision"`
	ExpiryPrecision    string `json:"expiry_precision"`
	// CertificationBlocked is true while the permit is in AUTHORITY_CONFLICT.
	CertificationBlocked bool `json:"certification_blocked"`
	// AuthorityVerified is always false: the permit is carried as given and not checked with the authority.
	AuthorityVerified bool `json:"authority_verified"`
	// VerificationStatus is always UNVERIFIED and AuthorityAdapter always NOT_CONNECTED (ZS-LEG-DEC-055 L15): every
	// authority act on a permit is a record of what was entered, never confirmed with a regulator.
	VerificationStatus string `json:"verification_status"`
	AuthorityAdapter   string `json:"authority_adapter"`
}

// Derive sets the fields that depend on today's date.
func (p *Permit) Derive(today string) {
	p.EffectiveStatus = string(p.Status)
	p.AuthorityVerified = false
	p.VerificationStatus, p.AuthorityAdapter = VerificationUnverified, AuthorityAdapterNotConnected
	p.DaysToExpiry = nil
	p.ExpiryBasis = ""
	p.CertificationBlocked = p.ConflictStatus == ConflictAuthority
	if p.Status == PermitExpired {
		p.ExpiryBasis = "AUTHORITY_EVIDENCE"
		return
	}
	if p.Status != PermitActive || p.ExpiresOn == "" {
		return
	}
	exp, e1 := time.Parse("2006-01-02", p.ExpiresOn)
	now, e2 := time.Parse("2006-01-02", today)
	if e1 != nil || e2 != nil {
		return
	}
	days := int(exp.Sub(now).Hours() / 24)
	p.DaysToExpiry = &days
	switch {
	case p.ExpiresOn < today:
		p.EffectiveStatus = "EXPIRED"
		p.ExpiryBasis = "DATE_ONLY"
	case p.RenewalAppliedOn != "":
		p.EffectiveStatus = "RENEWAL_PENDING"
	}
}

type PermitCondition struct {
	ConditionID string `json:"condition_id"`
	PermitID    string `json:"permit_id"`
	Description string `json:"description"`
	DueDate     string `json:"due_date,omitempty"`
	Status      string `json:"status"`
	// EffectiveStatus is OPEN, OVERDUE (dated, open, past due) or MET.
	EffectiveStatus string    `json:"effective_status"`
	MetOn           string    `json:"met_on,omitempty"`
	MetBy           string    `json:"met_by,omitempty"`
	EvidenceRef     string    `json:"evidence_ref,omitempty"`
	CreatedBy       string    `json:"created_by"`
	CreatedAt       time.Time `json:"created_at"`
	// A WAIVED condition was waived or removed by the authority, against its evidence. It is final.
	WaivedOn         string `json:"waived_on,omitempty"`
	WaivedBy         string `json:"waived_by,omitempty"`
	WaiveReason      string `json:"waive_reason,omitempty"`
	WaiveEvidenceRef string `json:"waive_evidence_ref,omitempty"`
	// PermitTitle is filled on the register-wide condition list.
	PermitTitle string `json:"permit_title,omitempty"`
}

// WaiveConditionRequest records that the authority waived or removed a condition. It rests on the authority's
// evidence: an entity does not release itself from a condition by saying so.
type WaiveConditionRequest struct {
	Reason      string `json:"reason"`
	WaivedOn    string `json:"waived_on,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
}

func (r *WaiveConditionRequest) Validate(today string) error {
	r.Reason, r.EvidenceRef = strings.TrimSpace(r.Reason), strings.TrimSpace(r.EvidenceRef)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: a condition is waived against the authority's evidence")
	}
	if r.WaivedOn == "" {
		r.WaivedOn = today
	}
	if !isDate(r.WaivedOn) {
		return errors.New("waived_on must be a date (YYYY-MM-DD)")
	}
	if r.WaivedOn > today {
		return errors.New("waived_on cannot be in the future")
	}
	return nil
}

// RenewalScheduleItem is one live permit with an expiry date and when its renewal notice falls due. The lead time is
// the entity's own (profile) or the stated default; it is configuration, not a legal rule (LeadSource says which).
type RenewalScheduleItem struct {
	PermitID       string `json:"permit_id"`
	Title          string `json:"title"`
	Authority      string `json:"authority"`
	JurisdictionID string `json:"jurisdiction_id"`
	Status         string `json:"status"`
	ExpiresOn      string `json:"expires_on"`
	DaysToExpiry   int    `json:"days_to_expiry"`
	LeadDays       int    `json:"lead_days"`
	// LeadSource is JURISDICTION_PROFILE, ENTITY_PROFILE or DEFAULT.
	LeadSource string `json:"lead_source"`
	// NoticeFrom is the date the renewal notice falls due: expires_on less the lead days.
	NoticeFrom            string `json:"notice_from"`
	RenewalApplied        bool   `json:"renewal_applied"`
	RenewalApplicationRef string `json:"renewal_application_ref,omitempty"`
	// DateBasis is always DATE_ONLY: the schedule is the stored expiry date, not the authority's word (spec 12.1).
	DateBasis string `json:"date_basis"`
}

func (c *PermitCondition) Derive(today string) {
	switch {
	case c.Status == "WAIVED":
		c.EffectiveStatus = "WAIVED"
	case c.Status == "MET":
		c.EffectiveStatus = "MET"
	case c.DueDate != "" && c.DueDate < today:
		c.EffectiveStatus = "OVERDUE"
	default:
		c.EffectiveStatus = "OPEN"
	}
}

// PermitScopeItem is one fact about what a permit covers: a site, an activity, a product or an area. The
// permits.scope text is carried as given; items are the structured form. An item is ended, never edited.
type PermitScopeItem struct {
	ScopeID   string    `json:"scope_id"`
	PermitID  string    `json:"permit_id"`
	Kind      string    `json:"kind"`
	Value     string    `json:"value"`
	Detail    string    `json:"detail,omitempty"`
	AddedBy   string    `json:"added_by"`
	AddedAt   time.Time `json:"added_at"`
	EndedOn   string    `json:"ended_on,omitempty"`
	EndedBy   string    `json:"ended_by,omitempty"`
	EndReason string    `json:"end_reason,omitempty"`
	// EffectiveStatus is ACTIVE or ENDED. Scope is as stated to the register: it is not checked with the authority.
	EffectiveStatus string `json:"effective_status"`
}

func (i *PermitScopeItem) Derive() {
	i.EffectiveStatus = "ACTIVE"
	if i.EndedOn != "" {
		i.EffectiveStatus = "ENDED"
	}
}

var permitScopeKinds = map[string]bool{"SITE": true, "ACTIVITY": true, "PRODUCT": true, "AREA": true, "OTHER": true}

type AddScopeItemRequest struct {
	Kind   string `json:"kind"`
	Value  string `json:"value"`
	Detail string `json:"detail,omitempty"`
}

type EndScopeItemRequest struct {
	EndedOn string `json:"ended_on,omitempty"`
	Reason  string `json:"reason"`
}

func (r *AddScopeItemRequest) Validate() error {
	r.Value, r.Detail = strings.TrimSpace(r.Value), strings.TrimSpace(r.Detail)
	if !permitScopeKinds[r.Kind] {
		return errors.New("kind must be SITE, ACTIVITY, PRODUCT, AREA or OTHER")
	}
	if r.Value == "" {
		return errors.New("value is required")
	}
	return nil
}

func (r *EndScopeItemRequest) Validate(today string) error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required: scope ends for a stated reason")
	}
	if r.EndedOn == "" {
		r.EndedOn = today
	}
	if !isDate(r.EndedOn) {
		return errors.New("ended_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

type PermitEvidence struct {
	EvidenceID  string    `json:"evidence_id"`
	PermitID    string    `json:"permit_id"`
	DocumentRef string    `json:"document_ref"`
	Description string    `json:"description,omitempty"`
	AddedBy     string    `json:"added_by"`
	AddedAt     time.Time `json:"added_at"`
	// LinkVerified is always false: the reference is not checked against document-vault-svc.
	LinkVerified bool `json:"link_verified"`
	// EvidenceDigest is the SHA-256 of the document as supplied; empty when none was given. EvidenceRole is GRANT,
	// AUTHORITY_ACTION or SUPPORTING. VerificationStatus is NOT_CHECKED until an independent reviewer decides.
	EvidenceDigest     string `json:"evidence_digest,omitempty"`
	EvidenceRole       string `json:"evidence_role"`
	VerificationStatus string `json:"verification_status"`
}

type PermitEvent struct {
	EventID    string                 `json:"event_id"`
	PermitID   string                 `json:"permit_id"`
	EventType  string                 `json:"event_type"`
	ActorID    string                 `json:"actor_id"`
	Detail     map[string]interface{} `json:"detail"`
	OccurredAt time.Time              `json:"occurred_at"`
}

// PermitSummary counts an entity's permits by derived status and lists what needs attention.
type PermitSummary struct {
	ByStatus          map[string]int `json:"by_status"`
	ExpiringWithin90  int            `json:"expiring_within_90_days"`
	OverdueConditions int            `json:"overdue_conditions"`
}

type PermitDetail struct {
	Permit
	OpenConditions    int `json:"open_conditions"`
	OverdueConditions int `json:"overdue_conditions"`
	EvidenceLinks     int `json:"evidence_links"`
	// Assurance says how far the register's record can be relied on: unverified evidence does not establish validity.
	Assurance *PermitAssurance `json:"assurance,omitempty"`
}

type CreatePermitRequest struct {
	LegalEntityID  string     `json:"legal_entity_id"`
	PermitType     PermitType `json:"permit_type"`
	Title          string     `json:"title"`
	Authority      string     `json:"authority"`
	JurisdictionID string     `json:"jurisdiction_id"`
	Scope          string     `json:"scope,omitempty"`
	AppliedOn      string     `json:"applied_on,omitempty"`
}

type RecordIssueRequest struct {
	PermitNo    string `json:"permit_no"`
	IssuedOn    string `json:"issued_on"`
	ValidFrom   string `json:"valid_from,omitempty"`
	ExpiresOn   string `json:"expires_on,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
	// EvidenceDigest (SHA-256, lower-case hex) and the precisions are optional; absent they stay unstated, not assumed.
	EvidenceDigest     string `json:"evidence_digest,omitempty"`
	IssuedPrecision    string `json:"issued_precision,omitempty"`
	ValidFromPrecision string `json:"valid_from_precision,omitempty"`
	ExpiryPrecision    string `json:"expiry_precision,omitempty"`
}

// SubmitApplicationRequest moves an application from preparation to the authority: PENDING, with the authority's own
// reference for it.
type SubmitApplicationRequest struct {
	SubmissionRef string `json:"submission_ref"`
	SubmittedOn   string `json:"submitted_on,omitempty"`
}

// RecordExpiryRequest records that the authority treats the permit as expired. It rests on the authority's evidence.
type RecordExpiryRequest struct {
	ExpiredOn   string `json:"expired_on"`
	EvidenceRef string `json:"evidence_ref"`
	Reason      string `json:"reason,omitempty"`
}

func (r *SubmitApplicationRequest) Validate(today string) error {
	r.SubmissionRef = strings.TrimSpace(r.SubmissionRef)
	if r.SubmissionRef == "" {
		return errors.New("submission_ref is required: the authority's reference for the application")
	}
	if r.SubmittedOn == "" {
		r.SubmittedOn = today
	}
	if !isDate(r.SubmittedOn) {
		return errors.New("submitted_on must be a date (YYYY-MM-DD)")
	}
	if r.SubmittedOn > today {
		return errors.New("submitted_on cannot be in the future")
	}
	return nil
}

func (r *RecordExpiryRequest) Validate(today string) error {
	r.EvidenceRef, r.Reason = strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.Reason)
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: expiry is recorded against the authority's evidence, not the date alone")
	}
	if r.ExpiredOn == "" {
		r.ExpiredOn = today
	}
	if !isDate(r.ExpiredOn) {
		return errors.New("expired_on must be a date (YYYY-MM-DD)")
	}
	if r.ExpiredOn > today {
		return errors.New("expired_on cannot be in the future")
	}
	if r.Reason == "" {
		r.Reason = "Expiry recorded against the authority's evidence"
	}
	return nil
}

type RenewalApplicationRequest struct {
	ApplicationRef string `json:"application_ref"`
	AppliedOn      string `json:"applied_on,omitempty"`
}

type RenewRequest struct {
	NewExpiresOn string `json:"new_expires_on"`
	RenewedOn    string `json:"renewed_on,omitempty"`
	EvidenceRef  string `json:"evidence_ref"`
}

type StatusChangeRequest struct {
	Reason      string `json:"reason"`
	EffectiveOn string `json:"effective_on,omitempty"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
	// EvidenceDigest is the optional SHA-256 of the evidence document.
	EvidenceDigest string `json:"evidence_digest,omitempty"`
}

type AddConditionRequest struct {
	Description string `json:"description"`
	DueDate     string `json:"due_date,omitempty"`
}

type MeetConditionRequest struct {
	MetOn       string `json:"met_on,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
}

type AddPermitEvidenceRequest struct {
	DocumentRef    string `json:"document_ref"`
	Description    string `json:"description,omitempty"`
	EvidenceDigest string `json:"evidence_digest,omitempty"`
}

func isDate(s string) bool { _, err := time.Parse("2006-01-02", s); return err == nil }

func (r *CreatePermitRequest) Validate() error {
	r.Title, r.Authority, r.JurisdictionID = strings.TrimSpace(r.Title), strings.TrimSpace(r.Authority), strings.TrimSpace(r.JurisdictionID)
	switch {
	case r.LegalEntityID == "":
		return errors.New("legal_entity_id is required")
	case !r.PermitType.Valid():
		return errors.New("permit_type must be BUSINESS_LICENCE, OPERATING_PERMIT, ENVIRONMENTAL, HEALTH_SAFETY, TAX_REGISTRATION, PROFESSIONAL, DATA_PROTECTION or OTHER")
	case r.Title == "" || len(r.Title) > 200:
		return errors.New("title is required (at most 200 characters)")
	case r.Authority == "" || r.JurisdictionID == "":
		return errors.New("authority and jurisdiction_id are required: a permit names who granted it and where")
	case r.AppliedOn != "" && !isDate(r.AppliedOn):
		return errors.New("applied_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *RecordIssueRequest) Validate() error {
	r.PermitNo, r.EvidenceRef, r.EvidenceDigest = strings.TrimSpace(r.PermitNo), strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.EvidenceDigest)
	switch {
	case r.PermitNo == "":
		return errors.New("permit_no is required")
	case r.EvidenceRef == "":
		return errors.New("evidence_ref is required: a permit is recorded as granted against the permit document")
	case !isDate(r.IssuedOn):
		return errors.New("issued_on must be a date (YYYY-MM-DD)")
	case r.ValidFrom != "" && !isDate(r.ValidFrom):
		return errors.New("valid_from must be a date (YYYY-MM-DD)")
	case r.ExpiresOn != "" && !isDate(r.ExpiresOn):
		return errors.New("expires_on must be a date (YYYY-MM-DD)")
	case r.EvidenceDigest != "" && !ValidDigest(r.EvidenceDigest):
		return errors.New("evidence_digest must be a lower-case hex SHA-256")
	case !ValidPrecision(r.IssuedPrecision) || !ValidPrecision(r.ValidFromPrecision) || !ValidPrecision(r.ExpiryPrecision):
		return errors.New("precision must be DAY, MONTH or YEAR")
	}
	if r.ValidFrom == "" {
		r.ValidFrom = r.IssuedOn
	}
	if r.ExpiresOn != "" && r.ExpiresOn < r.ValidFrom {
		return errors.New("expires_on cannot be before valid_from")
	}
	return nil
}

func (r *RenewalApplicationRequest) Validate(today string) error {
	r.ApplicationRef = strings.TrimSpace(r.ApplicationRef)
	if r.ApplicationRef == "" {
		return errors.New("application_ref is required")
	}
	if r.AppliedOn == "" {
		r.AppliedOn = today
	}
	if !isDate(r.AppliedOn) {
		return errors.New("applied_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *RenewRequest) Validate(today string) error {
	r.EvidenceRef = strings.TrimSpace(r.EvidenceRef)
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: a renewal is recorded against the renewed permit or the authority's notice")
	}
	if r.RenewedOn == "" {
		r.RenewedOn = today
	}
	if !isDate(r.RenewedOn) || !isDate(r.NewExpiresOn) {
		return errors.New("renewed_on and new_expires_on must be dates (YYYY-MM-DD)")
	}
	return nil
}

func (r *StatusChangeRequest) Validate(today string) error {
	r.Reason, r.EvidenceDigest = strings.TrimSpace(r.Reason), strings.TrimSpace(r.EvidenceDigest)
	if r.EvidenceDigest != "" && !ValidDigest(r.EvidenceDigest) {
		return errors.New("evidence_digest must be a lower-case hex SHA-256")
	}
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	if r.EffectiveOn == "" {
		r.EffectiveOn = today
	}
	if !isDate(r.EffectiveOn) {
		return errors.New("effective_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *AddConditionRequest) Validate() error {
	r.Description = strings.TrimSpace(r.Description)
	if r.Description == "" {
		return errors.New("description is required")
	}
	if r.DueDate != "" && !isDate(r.DueDate) {
		return errors.New("due_date must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *MeetConditionRequest) Validate(today string) error {
	r.EvidenceRef = strings.TrimSpace(r.EvidenceRef)
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: a condition is met against evidence, not a tick")
	}
	if r.MetOn == "" {
		r.MetOn = today
	}
	if !isDate(r.MetOn) {
		return errors.New("met_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *AddPermitEvidenceRequest) Validate() error {
	r.DocumentRef, r.EvidenceDigest = strings.TrimSpace(r.DocumentRef), strings.TrimSpace(r.EvidenceDigest)
	if r.DocumentRef == "" {
		return errors.New("document_ref is required")
	}
	if r.EvidenceDigest != "" && !ValidDigest(r.EvidenceDigest) {
		return errors.New("evidence_digest must be a lower-case hex SHA-256")
	}
	return nil
}
