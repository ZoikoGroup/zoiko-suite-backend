package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-09 Legal Matter / Case.
//
// A matter owns its own metadata, counsel, issues, deadlines, restricted evidence links, privilege class,
// settlement and closure. It does not own legal holds: RequestLegalHold asks retention-registry-svc, which owns
// hold semantics, to create a draft hold. Closing a matter never releases or relaxes a hold.

var (
	ErrMatterNotFound    = errors.New("legal matter not found")
	ErrMatterWrongStatus = errors.New("legal matter is not in a status that allows this step")
	ErrDeadlineNotFound  = errors.New("matter deadline not found")
	ErrDeadlineCompleted = errors.New("matter deadline is already completed")
	// ErrMatterCloseBlocked means closing would leave something unresolved: an open deadline or a hold that is
	// still in force or awaiting a decision.
	ErrMatterCloseBlocked = errors.New("matter cannot be closed")
	// ErrMatterHoldStatusUnknown means a hold's status could not be read, so closure is refused rather than guessed.
	ErrMatterHoldStatusUnknown = errors.New("the status of a hold on this matter could not be read")
	// ErrMatterChanged means something that bears on closing was added while the closure was being checked.
	ErrMatterChanged = errors.New("the matter changed while it was being checked: retry")
)

type MatterType string

var matterTypes = map[MatterType]bool{"LITIGATION": true, "REGULATORY": true, "EMPLOYMENT": true, "IP": true,
	"COMMERCIAL": true, "ADVISORY": true, "OTHER": true}

func (t MatterType) Valid() bool { return matterTypes[t] }

type MatterStatus string

const (
	// MatterIntake is a matter someone has asked legal to take on, not yet accepted.
	MatterIntake   MatterStatus = "INTAKE"
	MatterOpen     MatterStatus = "OPEN"
	MatterActive   MatterStatus = "ACTIVE"
	MatterSettling MatterStatus = "SETTLING"
	MatterClosed   MatterStatus = "CLOSED"
	// MatterOnHold is a matter paused by a stay or standstill. It stays readable and editable.
	MatterOnHold MatterStatus = "ON_HOLD"
	// MatterArchived is a closed matter put away: read-only, and out of the default list.
	MatterArchived MatterStatus = "ARCHIVED"
)

// Closed reports whether the matter is closed or archived, so nothing more may be added to it.
func (s MatterStatus) Closed() bool { return s == MatterClosed || s == MatterArchived }

type PrivilegeClass string

const (
	PrivilegeStandard     PrivilegeClass = "STANDARD"
	PrivilegeConfidential PrivilegeClass = "CONFIDENTIAL"
	PrivilegePrivileged   PrivilegeClass = "PRIVILEGED"
)

func (p PrivilegeClass) Valid() bool {
	return p == PrivilegeStandard || p == PrivilegeConfidential || p == PrivilegePrivileged
}

// Restricted reports whether the class limits a matter to its access list.
func (p PrivilegeClass) Restricted() bool {
	return p == PrivilegeConfidential || p == PrivilegePrivileged
}

type Matter struct {
	MatterID       string         `json:"matter_id"`
	TenantID       string         `json:"tenant_id"`
	LegalEntityID  string         `json:"legal_entity_id"`
	MatterType     MatterType     `json:"matter_type"`
	Title          string         `json:"title"`
	Description    string         `json:"description,omitempty"`
	Forum          string         `json:"forum,omitempty"`
	Jurisdiction   string         `json:"jurisdiction,omitempty"`
	Status         MatterStatus   `json:"status"`
	PrivilegeClass PrivilegeClass `json:"privilege_class"`
	IntakeRef      string         `json:"intake_ref,omitempty"`
	ContractID     string         `json:"contract_id,omitempty"`
	OpenedBy       string         `json:"opened_by"`
	OpenedAt       time.Time      `json:"opened_at"`

	SettlementRef      string   `json:"settlement_ref,omitempty"`
	SettlementAmount   *float64 `json:"settlement_amount,omitempty"`
	SettlementCurrency string   `json:"settlement_currency,omitempty"`
	SettlementDate     string   `json:"settlement_date,omitempty"`
	SettlementBy       string   `json:"settlement_by,omitempty"`

	ClosedBy    string     `json:"closed_by,omitempty"`
	ClosedAt    *time.Time `json:"closed_at,omitempty"`
	CloseBasis  string     `json:"close_basis,omitempty"`
	ReopenCount int        `json:"reopen_count"`

	// Set while ON_HOLD: why it was paused, by whom, and the status it resumes to.
	HoldReason   string       `json:"hold_reason,omitempty"`
	HeldBy       string       `json:"held_by,omitempty"`
	HeldAt       *time.Time   `json:"held_at,omitempty"`
	ResumeStatus MatterStatus `json:"resume_status,omitempty"`
	// Set while ARCHIVED.
	ArchivedBy    string     `json:"archived_by,omitempty"`
	ArchivedAt    *time.Time `json:"archived_at,omitempty"`
	ArchiveReason string     `json:"archive_reason,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	RowVersion int64 `json:"row_version"`
}

type Counsel struct {
	CounselID   string    `json:"counsel_id"`
	MatterID    string    `json:"matter_id"`
	Kind        string    `json:"kind"`
	DisplayName string    `json:"display_name"`
	PrincipalID string    `json:"principal_id,omitempty"`
	AccessFrom  string    `json:"access_from"`
	AccessUntil string    `json:"access_until,omitempty"`
	Scope       string    `json:"scope,omitempty"`
	AssignedBy  string    `json:"assigned_by"`
	AssignedAt  time.Time `json:"assigned_at"`
}

// ActiveOn reports whether the counsel's access window covers a date.
func (c Counsel) ActiveOn(date string) bool {
	return date >= c.AccessFrom && (c.AccessUntil == "" || date <= c.AccessUntil)
}

// OnAccessList reports whether a principal is on the matter's access list on a date: whoever opened the matter,
// or counsel acting as that principal inside their access window. It is judged separately from any ordinary
// role: a privileged matter is invisible to a principal who is not on the list, whatever else they may do.
func (m Matter) OnAccessList(principalID string, counsel []Counsel, date string, grants ...AccessGrant) bool {
	if principalID == "" {
		return false
	}
	if principalID == m.OpenedBy {
		return true
	}
	for _, c := range counsel {
		if c.PrincipalID == principalID && c.ActiveOn(date) {
			return true
		}
	}
	for _, g := range grants {
		if g.PrincipalID == principalID && g.ActiveOn(date) {
			return true
		}
	}
	return false
}

// CanSee reports whether a principal may see the matter at all.
func (m Matter) CanSee(principalID string, counsel []Counsel, date string, grants ...AccessGrant) bool {
	return !m.PrivilegeClass.Restricted() || m.OnAccessList(principalID, counsel, date, grants...)
}

type MatterIssue struct {
	IssueID     string    `json:"issue_id"`
	MatterID    string    `json:"matter_id"`
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	CreatedBy   string    `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
}

type MatterDeadline struct {
	DeadlineID       string `json:"deadline_id"`
	MatterID         string `json:"matter_id"`
	Title            string `json:"title"`
	DueDate          string `json:"due_date"`
	Basis            string `json:"basis"`
	OwnerPrincipalID string `json:"owner_principal_id,omitempty"`
	Status           string `json:"status"`
	// EffectiveStatus is OPEN, OVERDUE or COMPLETED, derived from the date.
	EffectiveStatus string    `json:"effective_status"`
	CompletedOn     string    `json:"completed_on,omitempty"`
	CompletedBy     string    `json:"completed_by,omitempty"`
	EvidenceRef     string    `json:"evidence_ref,omitempty"`
	CreatedBy       string    `json:"created_by"`
	CreatedAt       time.Time `json:"created_at"`
	// MatterTitle is filled on the register-wide deadline list.
	MatterTitle string `json:"matter_title,omitempty"`
}

// DeriveFor is Derive for a deadline whose matter may be paused: an open deadline on an ON_HOLD matter is shown as
// ON_HOLD, not overdue, because the pause stops the date being counted against the team. The date is untouched.
func (d *MatterDeadline) DeriveFor(today string, matterOnHold bool) {
	d.Derive(today)
	if matterOnHold && d.Status != "COMPLETED" {
		d.EffectiveStatus = "ON_HOLD"
	}
}

func (d *MatterDeadline) Derive(today string) {
	switch {
	case d.Status == "COMPLETED":
		d.EffectiveStatus = "COMPLETED"
	case d.DueDate < today:
		d.EffectiveStatus = "OVERDUE"
	default:
		d.EffectiveStatus = "OPEN"
	}
}

type MatterEvidence struct {
	EvidenceID  string    `json:"evidence_id"`
	MatterID    string    `json:"matter_id"`
	DocumentRef string    `json:"document_ref"`
	Description string    `json:"description,omitempty"`
	AddedBy     string    `json:"added_by"`
	AddedAt     time.Time `json:"added_at"`
	// LinkVerified is always false: the reference is carried as given and not checked against document-vault-svc.
	LinkVerified bool `json:"link_verified"`
}

type HoldRequest struct {
	RequestID        string    `json:"request_id"`
	MatterID         string    `json:"matter_id"`
	HoldID           string    `json:"hold_id,omitempty"`
	Status           string    `json:"status"`
	Reason           string    `json:"reason"`
	ScopeDescription string    `json:"scope_description"`
	Authority        string    `json:"authority"`
	Failure          string    `json:"failure,omitempty"`
	RequestedBy      string    `json:"requested_by"`
	RequestedAt      time.Time `json:"requested_at"`
	// HoldStatus is the live status of the hold in retention-registry-svc (DRAFT, ACTIVE, RELEASED, VOIDED), or
	// UNAVAILABLE when it could not be read. It is never stored here.
	HoldStatus string `json:"hold_status,omitempty"`
}

type MatterEvent struct {
	EventID    string                 `json:"event_id"`
	MatterID   string                 `json:"matter_id"`
	EventType  string                 `json:"event_type"`
	ActorID    string                 `json:"actor_id"`
	Detail     map[string]interface{} `json:"detail"`
	OccurredAt time.Time              `json:"occurred_at"`
}

// MatterDetail is the matter with the counts a console needs, so it does not fetch every list to draw a header.
type MatterDetail struct {
	Matter
	CounselCount      int `json:"counsel_count"`
	IssueCount        int `json:"issue_count"`
	OpenDeadlines     int `json:"open_deadlines"`
	OverdueDeadlines  int `json:"overdue_deadlines"`
	HoldRequestCount  int `json:"hold_request_count"`
	EvidenceLinkCount int `json:"evidence_link_count"`
}

type OpenMatterRequest struct {
	LegalEntityID  string         `json:"legal_entity_id"`
	MatterType     MatterType     `json:"matter_type"`
	Title          string         `json:"title"`
	Description    string         `json:"description,omitempty"`
	Forum          string         `json:"forum,omitempty"`
	Jurisdiction   string         `json:"jurisdiction,omitempty"`
	PrivilegeClass PrivilegeClass `json:"privilege_class,omitempty"`
	IntakeRef      string         `json:"intake_ref,omitempty"`
	ContractID     string         `json:"contract_id,omitempty"`
	// AsIntake opens the matter as an intake request, to be accepted or declined, instead of straight to OPEN.
	AsIntake bool `json:"as_intake,omitempty"`
}

type AssignCounselRequest struct {
	Kind        string `json:"kind"`
	DisplayName string `json:"display_name"`
	PrincipalID string `json:"principal_id,omitempty"`
	AccessFrom  string `json:"access_from,omitempty"`
	AccessUntil string `json:"access_until,omitempty"`
	Scope       string `json:"scope,omitempty"`
}

type AddIssueRequest struct {
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
}

type AddDeadlineRequest struct {
	Title            string `json:"title"`
	DueDate          string `json:"due_date"`
	Basis            string `json:"basis"`
	OwnerPrincipalID string `json:"owner_principal_id,omitempty"`
}

type CompleteDeadlineRequest struct {
	CompletedOn string `json:"completed_on,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
}

type ClassifyPrivilegeRequest struct {
	PrivilegeClass PrivilegeClass `json:"privilege_class"`
	Reason         string         `json:"reason"`
}

type AddEvidenceRequest struct {
	DocumentRef string `json:"document_ref"`
	Description string `json:"description,omitempty"`
}

type RequestHoldRequest struct {
	Reason           string `json:"reason"`
	ScopeDescription string `json:"scope_description"`
	Authority        string `json:"authority"`
}

type RecordSettlementRequest struct {
	SettlementRef string   `json:"settlement_ref"`
	Amount        *float64 `json:"amount,omitempty"`
	Currency      string   `json:"currency,omitempty"`
	SettledOn     string   `json:"settled_on"`
}

type CloseMatterRequest struct {
	CloseBasis string `json:"close_basis"`
}

type ReopenMatterRequest struct {
	Reason string `json:"reason"`
}

func isDate(s string) bool { _, err := time.Parse("2006-01-02", s); return err == nil }

func (r *OpenMatterRequest) Validate() error {
	r.Title = strings.TrimSpace(r.Title)
	if r.PrivilegeClass == "" {
		r.PrivilegeClass = PrivilegeStandard
	}
	switch {
	case r.LegalEntityID == "":
		return errors.New("legal_entity_id is required")
	case !r.MatterType.Valid():
		return errors.New("matter_type must be LITIGATION, REGULATORY, EMPLOYMENT, IP, COMMERCIAL, ADVISORY or OTHER")
	case r.Title == "" || len(r.Title) > 200:
		return errors.New("title is required (at most 200 characters)")
	case !r.PrivilegeClass.Valid():
		return errors.New("privilege_class must be STANDARD, CONFIDENTIAL or PRIVILEGED")
	}
	return nil
}

func (r *AssignCounselRequest) Validate(today string) error {
	r.DisplayName = strings.TrimSpace(r.DisplayName)
	if r.Kind != "INTERNAL" && r.Kind != "EXTERNAL" {
		return errors.New("kind must be INTERNAL or EXTERNAL")
	}
	if r.DisplayName == "" {
		return errors.New("display_name is required")
	}
	if r.AccessFrom == "" {
		r.AccessFrom = today
	}
	if !isDate(r.AccessFrom) || (r.AccessUntil != "" && !isDate(r.AccessUntil)) {
		return errors.New("access_from and access_until must be dates (YYYY-MM-DD)")
	}
	if r.AccessUntil != "" && r.AccessUntil < r.AccessFrom {
		return errors.New("access_until cannot be before access_from")
	}
	if r.Kind == "EXTERNAL" && (r.AccessUntil == "" || strings.TrimSpace(r.Scope) == "") {
		return errors.New("external counsel needs access_until and a scope: their access is bounded in time and scope")
	}
	return nil
}

func (r *AddIssueRequest) Validate() error {
	r.Title = strings.TrimSpace(r.Title)
	if r.Title == "" {
		return errors.New("title is required")
	}
	return nil
}

func (r *AddDeadlineRequest) Validate() error {
	r.Title, r.Basis = strings.TrimSpace(r.Title), strings.TrimSpace(r.Basis)
	if r.Title == "" || r.Basis == "" {
		return errors.New("title and basis are required: a deadline names what set its date")
	}
	if !isDate(r.DueDate) {
		return errors.New("due_date must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *CompleteDeadlineRequest) Validate(today string) error {
	r.EvidenceRef = strings.TrimSpace(r.EvidenceRef)
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: completing a deadline needs evidence, not a tick")
	}
	if r.CompletedOn == "" {
		r.CompletedOn = today
	}
	if !isDate(r.CompletedOn) {
		return errors.New("completed_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *ClassifyPrivilegeRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if !r.PrivilegeClass.Valid() {
		return errors.New("privilege_class must be STANDARD, CONFIDENTIAL or PRIVILEGED")
	}
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	return nil
}

func (r *AddEvidenceRequest) Validate() error {
	r.DocumentRef = strings.TrimSpace(r.DocumentRef)
	if r.DocumentRef == "" {
		return errors.New("document_ref is required")
	}
	return nil
}

func (r *RequestHoldRequest) Validate() error {
	r.Reason, r.ScopeDescription, r.Authority = strings.TrimSpace(r.Reason), strings.TrimSpace(r.ScopeDescription), strings.TrimSpace(r.Authority)
	if r.Reason == "" || r.ScopeDescription == "" || r.Authority == "" {
		return errors.New("reason, scope_description and authority are required")
	}
	return nil
}

func (r *RecordSettlementRequest) Validate() error {
	r.SettlementRef = strings.TrimSpace(r.SettlementRef)
	r.Currency = strings.ToUpper(strings.TrimSpace(r.Currency))
	switch {
	case r.SettlementRef == "":
		return errors.New("settlement_ref is required (the settlement agreement or order)")
	case !isDate(r.SettledOn):
		return errors.New("settled_on must be a date (YYYY-MM-DD)")
	case r.Amount != nil && *r.Amount < 0:
		return errors.New("amount cannot be negative")
	case r.Amount != nil && len(r.Currency) != 3:
		return errors.New("currency (three letters) is required with an amount")
	}
	return nil
}

func (r *CloseMatterRequest) Validate() error {
	r.CloseBasis = strings.TrimSpace(r.CloseBasis)
	if r.CloseBasis == "" {
		return errors.New("close_basis is required")
	}
	return nil
}

func (r *ReopenMatterRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required: reopening is a controlled step")
	}
	return nil
}
