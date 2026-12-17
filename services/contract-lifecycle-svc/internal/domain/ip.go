package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-11 Intellectual Property register.
//
// The register records what an entity owns, where it is filed or registered, when it expires, the deadlines that
// keep it alive, and licences in and out. Whether a registration number exists at the IP office is not checked:
// RegistryVerified is always false and the register says so. An asset's standing on a date (for example EXPIRED)
// is derived from its dates and never stored.

var (
	ErrIPAssetNotFound     = errors.New("IP asset not found")
	ErrIPAssetWrongStatus  = errors.New("IP asset is not in a status that allows this step")
	ErrIPDeadlineNotFound  = errors.New("IP deadline not found")
	ErrIPDeadlineCompleted = errors.New("IP deadline is already completed")
	ErrIPLicenceNotFound   = errors.New("IP licence not found")
	ErrIPLicenceTerminated = errors.New("IP licence is already terminated")
	ErrIPExclusiveConflict = errors.New("an exclusive outbound licence cannot overlap another outbound licence for the same territory")
	// ErrIPLicenceBeyondExpiry refuses a licence that would outlive the asset it licenses.
	ErrIPLicenceBeyondExpiry = errors.New("a licence cannot outlive its asset: it must end on or before the asset expiry date")
	// ErrIPEvidenceRequired: an application or registration is recorded against the office's own document (LEG-CTRL-023).
	ErrIPEvidenceRequired = errors.New("an application or registration needs its source evidence from the office: evidence_ref is required")
	// ErrIPInstrumentNotExecuted: an assignment or licence that names a contract needs one that has been executed.
	ErrIPInstrumentNotExecuted = errors.New("the contract named as the instrument has not been executed")
	ErrIPExpiryNotExtended     = errors.New("a renewal must move the expiry date later")
	ErrIPRenewalNeedsExpiry    = errors.New("renewal deadline: new_expires_on is required")
)

type IPType string

var ipTypes = map[IPType]bool{"PATENT": true, "TRADEMARK": true, "COPYRIGHT": true, "DESIGN": true, "DOMAIN": true,
	"TRADE_SECRET": true, "OTHER": true}

func (t IPType) Valid() bool { return ipTypes[t] }

type IPStatus string

const (
	IPUnregistered IPStatus = "UNREGISTERED"
	IPPending      IPStatus = "PENDING"
	IPRegistered   IPStatus = "REGISTERED"
	IPAbandoned    IPStatus = "ABANDONED"
	IPAssignedOut  IPStatus = "ASSIGNED_OUT"
	// IPExpired is expiry recorded against the office's evidence. Final. An asset only past its date is reported as
	// expired, and says so (ExpiryBasis).
	IPExpired IPStatus = "EXPIRED"
	// IPCancelled is a right the office has cancelled or invalidated. Final.
	IPCancelled IPStatus = "CANCELLED"
)

// Final reports whether no further change to the asset is allowed.
func (s IPStatus) Final() bool {
	return s == IPAbandoned || s == IPAssignedOut || s == IPExpired || s == IPCancelled
}

type IPAsset struct {
	AssetID        string   `json:"asset_id"`
	TenantID       string   `json:"tenant_id"`
	LegalEntityID  string   `json:"legal_entity_id"`
	IPType         IPType   `json:"ip_type"`
	Title          string   `json:"title"`
	Description    string   `json:"description,omitempty"`
	Jurisdiction   string   `json:"jurisdiction,omitempty"`
	Status         IPStatus `json:"status"`
	ApplicationNo  string   `json:"application_no,omitempty"`
	FiledOn        string   `json:"filed_on,omitempty"`
	RegistrationNo string   `json:"registration_no,omitempty"`
	RegisteredOn   string   `json:"registered_on,omitempty"`
	ExpiresOn      string   `json:"expires_on,omitempty"`
	AbandonedOn    string   `json:"abandoned_on,omitempty"`
	AbandonReason  string   `json:"abandon_reason,omitempty"`
	Assignee       string   `json:"assignee,omitempty"`
	AssignedOn     string   `json:"assigned_on,omitempty"`
	AssignmentRef  string   `json:"assignment_ref,omitempty"`
	// AssignmentContractID is the executed contract that is the assignment instrument. Empty on an asset assigned
	// before it was required.
	AssignmentContractID string `json:"assignment_contract_id,omitempty"`
	// OfficeEndedOn and OfficeEndReason are set when the office expired or cancelled the right (EXPIRED, CANCELLED).
	OfficeEndedOn   string `json:"office_ended_on,omitempty"`
	OfficeEndReason string `json:"office_end_reason,omitempty"`
	// ExpiryBasis says what an EXPIRED reading rests on: AUTHORITY_EVIDENCE (the office's record) or DATE_ONLY (the
	// stored expiry date has passed and nothing from the office says so). A calculation is not the office's word.
	ExpiryBasis string `json:"expiry_basis,omitempty"`
	// Priority is the earlier filing this right claims priority from. Recorded once, against the office document.
	PriorityDate          string `json:"priority_date,omitempty"`
	PriorityCountry       string `json:"priority_country,omitempty"`
	PriorityApplicationNo string `json:"priority_application_no,omitempty"`
	// PriorityCountryCheck says whether jurisdiction-rules-svc knows PriorityCountry: VERIFIED, UNKNOWN_TO_RULES_SERVICE,
	// RETIRED, AMBIGUOUS or NOT_CHECKED (not asked, or no usable answer).
	PriorityCountryCheck string `json:"priority_country_check,omitempty"`
	// PriorityPeriodCheck is NOT_CHECKED whenever a priority claim is set: the period it must fall in is not applied.
	PriorityPeriodCheck string `json:"priority_period_check,omitempty"`
	// SourceEvidenceRef is the office document for an application or registration given at creation. It is stored as
	// evidence in the same transaction and is not part of the asset itself.
	SourceEvidenceRef string    `json:"-"`
	CreatedBy         string    `json:"created_by"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	RowVersion        int64     `json:"row_version"`

	// Derived on read, never stored.
	EffectiveStatus string `json:"effective_status"`
	DaysToExpiry    *int   `json:"days_to_expiry,omitempty"`
	// RegistryVerified is always false: the registration is carried as given and not checked with the IP office.
	RegistryVerified bool `json:"registry_verified"`
}

// Derive sets the fields that depend on today's date. A REGISTERED asset past its expiry date is EXPIRED unless a
// renewal has moved the date; the stored status is left as it was.
func (a *IPAsset) Derive(today string) {
	a.EffectiveStatus = string(a.Status)
	a.RegistryVerified = false
	a.DaysToExpiry = nil
	a.ExpiryBasis = ""
	a.PriorityPeriodCheck = ""
	if a.PriorityDate != "" {
		a.PriorityPeriodCheck = PriorityPeriodNotChecked
	}
	if a.Status == IPExpired {
		a.ExpiryBasis = "AUTHORITY_EVIDENCE"
		return
	}
	if a.ExpiresOn == "" {
		return
	}
	exp, err1 := time.Parse("2006-01-02", a.ExpiresOn)
	now, err2 := time.Parse("2006-01-02", today)
	if err1 != nil || err2 != nil {
		return
	}
	if a.Status == IPRegistered {
		days := int(exp.Sub(now).Hours() / 24)
		a.DaysToExpiry = &days
		if a.ExpiresOn < today {
			a.EffectiveStatus = "EXPIRED"
			a.ExpiryBasis = "DATE_ONLY"
		}
	}
}

type IPDeadline struct {
	DeadlineID string `json:"deadline_id"`
	AssetID    string `json:"asset_id"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	DueDate    string `json:"due_date"`
	Basis      string `json:"basis"`
	Status     string `json:"status"`
	// EffectiveStatus is OPEN, OVERDUE or COMPLETED, derived from the date.
	EffectiveStatus string    `json:"effective_status"`
	CompletedOn     string    `json:"completed_on,omitempty"`
	CompletedBy     string    `json:"completed_by,omitempty"`
	EvidenceRef     string    `json:"evidence_ref,omitempty"`
	CreatedBy       string    `json:"created_by"`
	CreatedAt       time.Time `json:"created_at"`
	// AssetTitle is filled on the register-wide deadline list.
	AssetTitle string `json:"asset_title,omitempty"`
}

func (d *IPDeadline) Derive(today string) {
	switch {
	case d.Status == "COMPLETED":
		d.EffectiveStatus = "COMPLETED"
	case d.DueDate < today:
		d.EffectiveStatus = "OVERDUE"
	default:
		d.EffectiveStatus = "OPEN"
	}
}

type IPLicence struct {
	LicenceID         string    `json:"licence_id"`
	AssetID           string    `json:"asset_id"`
	Direction         string    `json:"direction"`
	CounterpartyName  string    `json:"counterparty_name"`
	ContractID        string    `json:"contract_id,omitempty"`
	Territory         string    `json:"territory"`
	FieldOfUse        string    `json:"field_of_use,omitempty"`
	Exclusive         bool      `json:"exclusive"`
	StartsOn          string    `json:"starts_on"`
	EndsOn            string    `json:"ends_on,omitempty"`
	TerminatedOn      string    `json:"terminated_on,omitempty"`
	TerminatedBy      string    `json:"terminated_by,omitempty"`
	TerminationReason string    `json:"termination_reason,omitempty"`
	CreatedBy         string    `json:"created_by"`
	CreatedAt         time.Time `json:"created_at"`
	// EffectiveStatus is SCHEDULED, ACTIVE, EXPIRED or TERMINATED, derived from the dates.
	EffectiveStatus string `json:"effective_status"`
}

func (l *IPLicence) Derive(today string) {
	switch {
	case l.TerminatedOn != "" && l.TerminatedOn <= today:
		l.EffectiveStatus = "TERMINATED"
	case l.StartsOn > today:
		l.EffectiveStatus = "SCHEDULED"
	case l.EndsOn != "" && l.EndsOn < today:
		l.EffectiveStatus = "EXPIRED"
	default:
		l.EffectiveStatus = "ACTIVE"
	}
}

// Overlaps reports whether two licences' periods overlap, treating termination as an early end.
func (l IPLicence) Overlaps(o IPLicence) bool {
	end := func(x IPLicence) string {
		e := x.EndsOn
		if x.TerminatedOn != "" && (e == "" || x.TerminatedOn < e) {
			e = x.TerminatedOn
		}
		return e
	}
	le, oe := end(l), end(o)
	return (le == "" || o.StartsOn <= le) && (oe == "" || l.StartsOn <= oe)
}

type IPEvidence struct {
	EvidenceID  string    `json:"evidence_id"`
	AssetID     string    `json:"asset_id"`
	DocumentRef string    `json:"document_ref"`
	Description string    `json:"description,omitempty"`
	AddedBy     string    `json:"added_by"`
	AddedAt     time.Time `json:"added_at"`
	// LinkVerified is always false: the reference is not checked against document-vault-svc.
	LinkVerified bool `json:"link_verified"`
}

type IPEvent struct {
	EventID    string                 `json:"event_id"`
	AssetID    string                 `json:"asset_id"`
	EventType  string                 `json:"event_type"`
	ActorID    string                 `json:"actor_id"`
	Detail     map[string]interface{} `json:"detail"`
	OccurredAt time.Time              `json:"occurred_at"`
}

// IPAssetDetail is the asset with the counts a console needs for its header.
type IPAssetDetail struct {
	IPAsset
	OpenDeadlines    int `json:"open_deadlines"`
	OverdueDeadlines int `json:"overdue_deadlines"`
	ActiveLicences   int `json:"active_licences"`
	EvidenceLinks    int `json:"evidence_links"`
	// The IP model counts: ownership changes recorded, live classes, territories, and active encumbrances.
	OwnershipChanges   int `json:"ownership_changes"`
	ActiveClasses      int `json:"active_classes"`
	Territories        int `json:"territories"`
	ActiveEncumbrances int `json:"active_encumbrances"`
	// CurrentOwner is the owner of record, or the owning legal entity when no change has been recorded.
	CurrentOwner *IPCurrentOwner `json:"current_owner,omitempty"`
}

type CreateIPAssetRequest struct {
	LegalEntityID  string `json:"legal_entity_id"`
	IPType         IPType `json:"ip_type"`
	Title          string `json:"title"`
	Description    string `json:"description,omitempty"`
	Jurisdiction   string `json:"jurisdiction,omitempty"`
	ApplicationNo  string `json:"application_no,omitempty"`
	FiledOn        string `json:"filed_on,omitempty"`
	RegistrationNo string `json:"registration_no,omitempty"`
	RegisteredOn   string `json:"registered_on,omitempty"`
	ExpiresOn      string `json:"expires_on,omitempty"`
	// EvidenceRef is the office document for the application or registration given. Required with either.
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

// InitialStatus is REGISTERED when registration details are given, PENDING when only an application is, and
// UNREGISTERED otherwise.
func (r *CreateIPAssetRequest) InitialStatus() IPStatus {
	switch {
	case r.RegistrationNo != "":
		return IPRegistered
	case r.ApplicationNo != "":
		return IPPending
	}
	return IPUnregistered
}

type RecordRegistrationRequest struct {
	RegistrationNo string `json:"registration_no"`
	RegisteredOn   string `json:"registered_on"`
	ExpiresOn      string `json:"expires_on,omitempty"`
	// EvidenceRef is the registration certificate or office notice. Required: a registration is not recorded on a bare number.
	EvidenceRef string `json:"evidence_ref"`
}

// RecordIPExpiryRequest records that the office treats a registered right as expired, against its evidence.
type RecordIPExpiryRequest struct {
	ExpiredOn   string `json:"expired_on"`
	EvidenceRef string `json:"evidence_ref"`
	Reason      string `json:"reason,omitempty"`
}

// CancelIPRightRequest records that the office cancelled or invalidated the right, against its evidence.
type CancelIPRightRequest struct {
	CancelledOn string `json:"cancelled_on"`
	EvidenceRef string `json:"evidence_ref"`
	Reason      string `json:"reason"`
}

func (r *RecordIPExpiryRequest) Validate(today string) error {
	r.EvidenceRef, r.Reason = strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.Reason)
	if r.EvidenceRef == "" {
		return ErrIPEvidenceRequired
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
		r.Reason = "Expiry recorded against the office's evidence"
	}
	return nil
}

func (r *CancelIPRightRequest) Validate(today string) error {
	r.EvidenceRef, r.Reason = strings.TrimSpace(r.EvidenceRef), strings.TrimSpace(r.Reason)
	if r.EvidenceRef == "" {
		return ErrIPEvidenceRequired
	}
	if r.Reason == "" {
		return errors.New("reason is required: why the office cancelled the right")
	}
	if r.CancelledOn == "" {
		r.CancelledOn = today
	}
	if !isDate(r.CancelledOn) {
		return errors.New("cancelled_on must be a date (YYYY-MM-DD)")
	}
	if r.CancelledOn > today {
		return errors.New("cancelled_on cannot be in the future")
	}
	return nil
}

type AddIPDeadlineRequest struct {
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	DueDate string `json:"due_date"`
	Basis   string `json:"basis"`
}

type CompleteIPDeadlineRequest struct {
	CompletedOn string `json:"completed_on,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
	// NewExpiresOn is required to complete a RENEWAL deadline: the renewal moves the asset's expiry date.
	NewExpiresOn string `json:"new_expires_on,omitempty"`
}

type AddLicenceRequest struct {
	Direction        string `json:"direction"`
	CounterpartyName string `json:"counterparty_name"`
	ContractID       string `json:"contract_id,omitempty"`
	Territory        string `json:"territory"`
	FieldOfUse       string `json:"field_of_use,omitempty"`
	Exclusive        bool   `json:"exclusive,omitempty"`
	StartsOn         string `json:"starts_on"`
	EndsOn           string `json:"ends_on,omitempty"`
}

type TerminateLicenceRequest struct {
	TerminatedOn string `json:"terminated_on,omitempty"`
	Reason       string `json:"reason"`
}

type AssignIPAssetRequest struct {
	Assignee   string `json:"assignee"`
	AssignedOn string `json:"assigned_on"`
	// ContractID is the executed contract that is the assignment instrument. Required (spec T35).
	ContractID string `json:"contract_id"`
	// AssignmentRef optionally identifies the deed within it.
	AssignmentRef string `json:"assignment_ref,omitempty"`
}

type AbandonIPAssetRequest struct {
	AbandonedOn string `json:"abandoned_on,omitempty"`
	Reason      string `json:"reason"`
}

type AddIPEvidenceRequest struct {
	DocumentRef string `json:"document_ref"`
	Description string `json:"description,omitempty"`
}

func (r *CreateIPAssetRequest) Validate() error {
	r.Title = strings.TrimSpace(r.Title)
	r.RegistrationNo, r.ApplicationNo = strings.TrimSpace(r.RegistrationNo), strings.TrimSpace(r.ApplicationNo)
	switch {
	case r.LegalEntityID == "":
		return errors.New("legal_entity_id is required")
	case !r.IPType.Valid():
		return errors.New("ip_type must be PATENT, TRADEMARK, COPYRIGHT, DESIGN, DOMAIN, TRADE_SECRET or OTHER")
	case r.Title == "" || len(r.Title) > 200:
		return errors.New("title is required (at most 200 characters)")
	}
	for _, d := range []string{r.FiledOn, r.RegisteredOn, r.ExpiresOn} {
		if d != "" && !isDate(d) {
			return errors.New("filed_on, registered_on and expires_on must be dates (YYYY-MM-DD)")
		}
	}
	if r.RegistrationNo != "" && r.RegisteredOn == "" {
		return errors.New("registered_on is required with a registration_no")
	}
	if r.RegistrationNo == "" && r.RegisteredOn != "" {
		return errors.New("registration_no is required with registered_on")
	}
	if r.ExpiresOn != "" && r.RegisteredOn != "" && r.ExpiresOn < r.RegisteredOn {
		return errors.New("expires_on cannot be before registered_on")
	}
	if r.ExpiresOn != "" && r.RegistrationNo == "" {
		return errors.New("expires_on applies to a registered asset: give the registration details too")
	}
	r.EvidenceRef = strings.TrimSpace(r.EvidenceRef)
	if (r.ApplicationNo != "" || r.RegistrationNo != "") && r.EvidenceRef == "" {
		return ErrIPEvidenceRequired
	}
	return nil
}

func (r *RecordRegistrationRequest) Validate() error {
	r.RegistrationNo = strings.TrimSpace(r.RegistrationNo)
	switch {
	case r.RegistrationNo == "":
		return errors.New("registration_no is required")
	case !isDate(r.RegisteredOn):
		return errors.New("registered_on must be a date (YYYY-MM-DD)")
	case r.ExpiresOn != "" && !isDate(r.ExpiresOn):
		return errors.New("expires_on must be a date (YYYY-MM-DD)")
	case r.ExpiresOn != "" && r.ExpiresOn < r.RegisteredOn:
		return errors.New("expires_on cannot be before registered_on")
	}
	r.EvidenceRef = strings.TrimSpace(r.EvidenceRef)
	if r.EvidenceRef == "" {
		return ErrIPEvidenceRequired
	}
	return nil
}

func (r *AddIPDeadlineRequest) Validate() error {
	r.Title, r.Basis = strings.TrimSpace(r.Title), strings.TrimSpace(r.Basis)
	if r.Kind != "RENEWAL" && r.Kind != "MAINTENANCE_FEE" && r.Kind != "OFFICE_ACTION" && r.Kind != "OTHER" {
		return errors.New("kind must be RENEWAL, MAINTENANCE_FEE, OFFICE_ACTION or OTHER")
	}
	if r.Title == "" || r.Basis == "" {
		return errors.New("title and basis are required: a deadline names what set its date")
	}
	if !isDate(r.DueDate) {
		return errors.New("due_date must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *CompleteIPDeadlineRequest) Validate(today string) error {
	r.EvidenceRef = strings.TrimSpace(r.EvidenceRef)
	if r.EvidenceRef == "" {
		return errors.New("evidence_ref is required: completing a deadline needs evidence (the receipt or filing), not a tick")
	}
	if r.CompletedOn == "" {
		r.CompletedOn = today
	}
	if !isDate(r.CompletedOn) || (r.NewExpiresOn != "" && !isDate(r.NewExpiresOn)) {
		return errors.New("completed_on and new_expires_on must be dates (YYYY-MM-DD)")
	}
	return nil
}

func (r *AddLicenceRequest) Validate() error {
	r.CounterpartyName, r.Territory = strings.TrimSpace(r.CounterpartyName), strings.TrimSpace(r.Territory)
	switch {
	case r.Direction != "IN" && r.Direction != "OUT":
		return errors.New("direction must be IN or OUT")
	case r.CounterpartyName == "" || r.Territory == "":
		return errors.New("counterparty_name and territory are required")
	case !isDate(r.StartsOn) || (r.EndsOn != "" && !isDate(r.EndsOn)):
		return errors.New("starts_on and ends_on must be dates (YYYY-MM-DD)")
	case r.EndsOn != "" && r.EndsOn < r.StartsOn:
		return errors.New("ends_on cannot be before starts_on")
	}
	return nil
}

// CheckAgainstAssetExpiry refuses a licence that would outlive its asset. An asset with a known expiry date
// (a registered one) needs a licence with an end date on or before it; an open-ended licence would outlive it by
// definition. An asset with no expiry date has nothing to check against, so any licence is accepted. The renewal
// that moves the expiry later is what makes room for a longer licence: grant it after the renewal is recorded.
func (r *AddLicenceRequest) CheckAgainstAssetExpiry(assetExpiresOn string) error {
	if assetExpiresOn == "" {
		return nil
	}
	if r.EndsOn == "" || r.EndsOn > assetExpiresOn {
		return ErrIPLicenceBeyondExpiry
	}
	return nil
}

func (r *TerminateLicenceRequest) Validate(today string) error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	if r.TerminatedOn == "" {
		r.TerminatedOn = today
	}
	if !isDate(r.TerminatedOn) {
		return errors.New("terminated_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *AssignIPAssetRequest) Validate() error {
	r.Assignee, r.AssignmentRef, r.ContractID = strings.TrimSpace(r.Assignee), strings.TrimSpace(r.AssignmentRef), strings.TrimSpace(r.ContractID)
	if r.Assignee == "" || r.ContractID == "" {
		return errors.New("assignee and contract_id are required: an assignment needs its executed instrument")
	}
	if !isDate(r.AssignedOn) {
		return errors.New("assigned_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *AbandonIPAssetRequest) Validate(today string) error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	if r.AbandonedOn == "" {
		r.AbandonedOn = today
	}
	if !isDate(r.AbandonedOn) {
		return errors.New("abandoned_on must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *AddIPEvidenceRequest) Validate() error {
	r.DocumentRef = strings.TrimSpace(r.DocumentRef)
	if r.DocumentRef == "" {
		return errors.New("document_ref is required")
	}
	return nil
}
