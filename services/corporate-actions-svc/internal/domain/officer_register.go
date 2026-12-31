package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-02 Director / Officer Register.
//
// An appointment is a statutory office relationship. It is never an IAM role: recording one grants no
// application access. The stored status is the lifecycle step reached; ACTIVE and EXPIRED are derived from the
// dates and never stored. Resignation and removal end the office from a date and never delete the tenure.

var (
	ErrOfficerNotFound    = errors.New("officer appointment not found")
	ErrOfficerWrongStatus = errors.New("officer appointment is not in a status that allows this step")
	ErrOfficerOverlap     = errors.New("this person already holds this office in the legal entity for an overlapping period")
	// ErrOfficerBasisMissing means a governance basis the step needs (a resolution, consent evidence) is absent.
	ErrOfficerBasisMissing = errors.New("governance basis is missing")
	ErrOfficerDate         = errors.New("date is outside the appointment's term")
)

type OfficeCategory string

const (
	OfficeDirector OfficeCategory = "DIRECTOR"
	OfficeOfficer  OfficeCategory = "OFFICER"
)

func (c OfficeCategory) Valid() bool { return c == OfficeDirector || c == OfficeOfficer }

// OfficerStatus is the lifecycle step reached and stored. Proposed, Approved, Appointed, then Resigned or Removed.
type OfficerStatus string

const (
	OfficerProposed  OfficerStatus = "PROPOSED"
	OfficerApproved  OfficerStatus = "APPROVED"
	OfficerAppointed OfficerStatus = "APPOINTED"
	OfficerResigned  OfficerStatus = "RESIGNED"
	OfficerRemoved   OfficerStatus = "REMOVED"
)

const (
	EndBasisResignation = "RESIGNATION"
	EndBasisRemoval     = "REMOVAL"
	endBasisExpiry      = "EXPIRY"
)

type OfficerAppointment struct {
	AppointmentID  string         `json:"appointment_id"`
	TenantID       string         `json:"tenant_id"`
	LegalEntityID  string         `json:"legal_entity_id"`
	PersonID       string         `json:"person_id"`
	OfficeCategory OfficeCategory `json:"office_category"`
	OfficeTitle    string         `json:"office_title"`
	Status         OfficerStatus  `json:"status"`
	// EffectiveStatus is derived at read time from the dates: ACTIVE, EXPIRED and the like.
	EffectiveStatus string `json:"effective_status"`
	TermStart       string `json:"term_start"`
	TermEnd         string `json:"term_end,omitempty"`
	ResolutionID    string `json:"resolution_id,omitempty"`
	ConsentRef      string `json:"consent_ref,omitempty"`
	EndedOn         string `json:"ended_on,omitempty"`
	EndBasis        string `json:"end_basis,omitempty"`
	EndReason       string `json:"end_reason,omitempty"`
	EndResolutionID string `json:"end_resolution_id,omitempty"`
	EndEvidenceRef  string `json:"end_evidence_ref,omitempty"`
	CreatedBy       string `json:"created_by"`
	ApprovedBy      string `json:"approved_by,omitempty"`
	AppointedBy     string `json:"appointed_by,omitempty"`
	EndedBy         string `json:"ended_by,omitempty"`
	// PersonIdentity and Eligibility say what was NOT checked: the person id is carried as given because the ORG
	// party service is not integrated, and no jurisdiction eligibility profile is connected.
	PersonIdentity  string     `json:"person_identity"`
	Eligibility     string     `json:"eligibility"`
	ApprovedAt      *time.Time `json:"approved_at,omitempty"`
	AppointedAt     *time.Time `json:"appointed_at,omitempty"`
	EndedRecordedAt *time.Time `json:"ended_recorded_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	// RowVersion counts the changes the appointment has been through; send it back as expected_version.
	RowVersion int64 `json:"row_version"`
}

// EffectiveEnd is the date the office stops: the earlier of the recorded end and the scheduled end of term, with
// the reason. It is empty while the office has no end.
func (a OfficerAppointment) EffectiveEnd() (date, basis string) {
	date, basis = a.EndedOn, a.EndBasis
	if a.TermEnd != "" && (date == "" || a.TermEnd < date) {
		date, basis = a.TermEnd, endBasisExpiry
	}
	return date, basis
}

// HeldOn reports whether the person held the office on a date. Only an appointment that was recorded counts.
func (a OfficerAppointment) HeldOn(date string) bool {
	switch a.Status {
	case OfficerAppointed, OfficerResigned, OfficerRemoved:
	default:
		return false
	}
	if date < a.TermStart {
		return false
	}
	end, _ := a.EffectiveEnd()
	return end == "" || date <= end
}

// Derive fills EffectiveStatus and the unverified-input markers for a read at today's date.
func (a *OfficerAppointment) Derive(today string) {
	a.PersonIdentity, a.Eligibility = "UNVERIFIED", "NOT_CHECKED"
	switch a.Status {
	case OfficerProposed, OfficerApproved:
		a.EffectiveStatus = string(a.Status)
		return
	}
	end, basis := a.EffectiveEnd()
	switch {
	case today < a.TermStart:
		a.EffectiveStatus = string(OfficerAppointed)
	case end != "" && today > end:
		switch basis {
		case EndBasisResignation:
			a.EffectiveStatus = string(OfficerResigned)
		case EndBasisRemoval:
			a.EffectiveStatus = string(OfficerRemoved)
		default:
			a.EffectiveStatus = "EXPIRED"
		}
	default:
		a.EffectiveStatus = "ACTIVE"
	}
}

// Overlaps reports whether two appointments of the same person to the same office cover any common day.
func Overlaps(a, b OfficerAppointment) bool {
	aEnd, _ := a.EffectiveEnd()
	bEnd, _ := b.EffectiveEnd()
	return (aEnd == "" || b.TermStart <= aEnd) && (bEnd == "" || a.TermStart <= bEnd)
}

type OfficerEvent struct {
	EventID       string                 `json:"event_id"`
	AppointmentID string                 `json:"appointment_id"`
	EventType     string                 `json:"event_type"`
	ActorID       string                 `json:"actor_id"`
	Detail        map[string]interface{} `json:"detail"`
	OccurredAt    time.Time              `json:"occurred_at"`
}

type OfficerFiling struct {
	FilingID      string    `json:"filing_id"`
	AppointmentID string    `json:"appointment_id"`
	FilingType    string    `json:"filing_type"`
	ReceiptRef    string    `json:"receipt_ref"`
	FiledOn       string    `json:"filed_on"`
	RecordedBy    string    `json:"recorded_by"`
	RecordedAt    time.Time `json:"recorded_at"`
}

// AppointmentEvidence is the full basis of an appointment: the record, its history and its registry filings.
type AppointmentEvidence struct {
	Appointment OfficerAppointment `json:"appointment"`
	Events      []OfficerEvent     `json:"events"`
	Filings     []OfficerFiling    `json:"filings"`
	// Attachments are the documents attached to the appointment (register_evidence, oldest first), each with the
	// document_check it was stored with (VERIFIED or NOT_CHECKED). Additive: always an array, empty when none.
	Attachments []RegisterEvidence `json:"attachments"`
	// RegistryAdapter says no filing adapter is connected: filings are recorded receipts, not verified.
	RegistryAdapter string `json:"registry_adapter"`
}

type ProposeAppointmentRequest struct {
	LegalEntityID  string         `json:"legal_entity_id"`
	PersonID       string         `json:"person_id"`
	OfficeCategory OfficeCategory `json:"office_category"`
	OfficeTitle    string         `json:"office_title"`
	TermStart      string         `json:"term_start"`
	TermEnd        string         `json:"term_end,omitempty"`
	ResolutionID   string         `json:"resolution_id,omitempty"`
}

type ApproveAppointmentRequest struct {
	ResolutionID string `json:"resolution_id,omitempty"`
}

type RecordAppointmentRequest struct {
	ConsentRef string `json:"consent_ref"`
}

type RecordResignationRequest struct {
	ResignedOn  string `json:"resigned_on"`
	Reason      string `json:"reason,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
}

type RemoveOfficerRequest struct {
	RemovedOn    string `json:"removed_on"`
	Reason       string `json:"reason"`
	ResolutionID string `json:"resolution_id"`
}

type RecordFilingRequest struct {
	FilingType string `json:"filing_type"`
	ReceiptRef string `json:"receipt_ref"`
	FiledOn    string `json:"filed_on"`
}

func validDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func (r *ProposeAppointmentRequest) Validate() error {
	r.OfficeTitle = strings.TrimSpace(r.OfficeTitle)
	switch {
	case r.LegalEntityID == "" || r.PersonID == "":
		return errors.New("legal_entity_id and person_id are required")
	case !r.OfficeCategory.Valid():
		return errors.New("office_category must be DIRECTOR or OFFICER")
	case r.OfficeTitle == "" || len(r.OfficeTitle) > 120:
		return errors.New("office_title is required (at most 120 characters)")
	case !validDate(r.TermStart):
		return errors.New("term_start must be a date (YYYY-MM-DD)")
	case r.TermEnd != "" && !validDate(r.TermEnd):
		return errors.New("term_end must be a date (YYYY-MM-DD)")
	case r.TermEnd != "" && r.TermEnd < r.TermStart:
		return errors.New("term_end cannot be before term_start")
	}
	return nil
}

func (r *RecordAppointmentRequest) Validate() error {
	r.ConsentRef = strings.TrimSpace(r.ConsentRef)
	if r.ConsentRef == "" {
		return errors.New("consent_ref is required: the officer's consent to act is part of the appointment evidence")
	}
	return nil
}

func (r *RecordResignationRequest) Validate() error {
	r.EvidenceRef = strings.TrimSpace(r.EvidenceRef)
	if !validDate(r.ResignedOn) {
		return errors.New("resigned_on must be a date (YYYY-MM-DD)")
	}
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required (the resignation notice)")
	}
	return nil
}

func (r *RemoveOfficerRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if !validDate(r.RemovedOn) {
		return errors.New("removed_on must be a date (YYYY-MM-DD)")
	}
	if r.Reason == "" || r.ResolutionID == "" {
		return errors.New("reason and resolution_id are required: a removal needs its governance basis")
	}
	return nil
}

func (r *RecordFilingRequest) Validate() error {
	r.ReceiptRef = strings.TrimSpace(r.ReceiptRef)
	if r.FilingType != "APPOINTMENT" && r.FilingType != "CESSATION" {
		return errors.New("filing_type must be APPOINTMENT or CESSATION")
	}
	if r.ReceiptRef == "" {
		return errors.New("receipt_ref is required (the registry receipt)")
	}
	if !validDate(r.FiledOn) {
		return errors.New("filed_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

type OfficerFilter struct {
	LegalEntityID  string
	PersonID       string
	OfficeCategory string
	Status         string
}
