package domain

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LEG-11 IP model: priority date, ownership history, classes, territories and encumbrances.
//
// All of it is carried as given. Nothing is checked with an IP office, a security register or
// jurisdiction-rules-svc: the *Check fields say NOT_CHECKED and are never anything else here.

var (
	ErrIPPriorityAlreadySet    = errors.New("a priority claim is already recorded for this asset and cannot be changed")
	ErrIPPriorityNotApplicable = errors.New("a priority claim applies to patents, trademarks and designs")
	ErrIPOwnershipOutOfOrder   = errors.New("an ownership change must take effect after the latest recorded change")
	ErrIPOwnerUnchanged        = errors.New("the named owner is already the owner of record")
	ErrIPOriginalOwnerFirst    = errors.New("ORIGINAL ownership can only be the first ownership entry; later entries record a change")
	ErrIPClassNotFound         = errors.New("IP class not found")
	ErrIPClassWithdrawn        = errors.New("IP class is already withdrawn")
	ErrIPClassDuplicate        = errors.New("this class is already recorded for the asset")
	ErrIPTerritoryNotFound     = errors.New("IP territory not found")
	ErrIPTerritoryFinal        = errors.New("this territory is refused or lapsed and cannot change")
	ErrIPTerritoryTransition   = errors.New("that status change is not allowed from the territory's current status")
	ErrIPTerritoryDuplicate    = errors.New("this territory is already recorded for the asset")
	ErrIPEncumbranceNotFound   = errors.New("IP encumbrance not found")
	ErrIPEncumbranceReleased   = errors.New("IP encumbrance is already released")
	// ErrIPFactEvidenceRequired: ownership, priority, territory and encumbrance facts are recorded against a document.
	ErrIPFactEvidenceRequired = errors.New("evidence_ref is required: this fact is recorded against a document, not on its own")
	// ErrIPEncumbered refuses to assign out or abandon an asset while a security interest or similar is active.
	ErrIPEncumbered = errors.New("the asset has an active encumbrance: release it before the asset is assigned out or abandoned")
)

// PriorityPeriodNotChecked is what the register says about the period a priority claim must fall in: the period
// differs by right and treaty and is not applied here.
const PriorityPeriodNotChecked = "NOT_CHECKED"

// NotChecked is the value of every office / register / code check field in this model.
const NotChecked = "NOT_CHECKED"

// ---- priority ----

type RecordIPPriorityRequest struct {
	PriorityDate          string `json:"priority_date"`
	PriorityCountry       string `json:"priority_country"`
	PriorityApplicationNo string `json:"priority_application_no"`
	// EvidenceRef is the office's priority document or filing receipt.
	EvidenceRef string `json:"evidence_ref"`
	// CountryCheck is what jurisdiction-rules-svc said about PriorityCountry; the handler sets it, never the caller.
	CountryCheck string `json:"-"`
}

var countryRe = regexp.MustCompile(`^[A-Z]{2}$`)

func (r *RecordIPPriorityRequest) Validate(today string) error {
	r.PriorityCountry = strings.ToUpper(strings.TrimSpace(r.PriorityCountry))
	r.PriorityApplicationNo, r.EvidenceRef = strings.TrimSpace(r.PriorityApplicationNo), strings.TrimSpace(r.EvidenceRef)
	switch {
	case !isDate(r.PriorityDate):
		return errors.New("priority_date must be a date (YYYY-MM-DD)")
	case r.PriorityDate > today:
		return errors.New("priority_date cannot be in the future")
	case !countryRe.MatchString(r.PriorityCountry):
		return errors.New("priority_country must be a two-letter code such as GB")
	case r.PriorityApplicationNo == "":
		return errors.New("priority_application_no is required: a priority claim names the earlier application")
	case r.EvidenceRef == "":
		return ErrIPFactEvidenceRequired
	}
	return nil
}

// PriorityApplies reports whether a priority claim makes sense for the right.
func PriorityApplies(t IPType) bool { return t == "PATENT" || t == "TRADEMARK" || t == "DESIGN" }

// ---- ownership ----

type IPOwnership struct {
	OwnershipID        string `json:"ownership_id"`
	AssetID            string `json:"asset_id"`
	OwnerName          string `json:"owner_name"`
	OwnerLegalEntityID string `json:"owner_legal_entity_id,omitempty"`
	Basis              string `json:"basis"`
	EffectiveFrom      string `json:"effective_from"`
	// EffectiveTo is derived: the day before the next entry takes effect. Empty for the current owner.
	EffectiveTo string `json:"effective_to,omitempty"`
	ContractID  string `json:"contract_id,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
	// OfficeRecordCheck is always NOT_CHECKED: the owner of record at the office is not compared.
	OfficeRecordCheck string    `json:"office_record_check"`
	RecordedBy        string    `json:"recorded_by"`
	RecordedAt        time.Time `json:"recorded_at"`
	Current           bool      `json:"current"`
}

// IPCurrentOwner is who owns the asset now, and where that comes from.
type IPCurrentOwner struct {
	OwnerName          string `json:"owner_name"`
	OwnerLegalEntityID string `json:"owner_legal_entity_id,omitempty"`
	// Source is OWNERSHIP_HISTORY (the latest recorded entry) or LEGAL_ENTITY_DEFAULT (nothing recorded yet, so the
	// owning legal entity of the asset is shown and no other claim is made).
	Source string `json:"source"`
	Since  string `json:"since,omitempty"`
}

type RecordIPOwnershipRequest struct {
	OwnerName          string `json:"owner_name"`
	OwnerLegalEntityID string `json:"owner_legal_entity_id,omitempty"`
	Basis              string `json:"basis"`
	EffectiveFrom      string `json:"effective_from"`
	// ContractID is the executed instrument. Required for an ASSIGNMENT.
	ContractID  string `json:"contract_id,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
}

var ipOwnershipBases = map[string]bool{"ORIGINAL": true, "ASSIGNMENT": true, "MERGER": true, "OPERATION_OF_LAW": true, "OTHER": true}

func (r *RecordIPOwnershipRequest) Validate(today string) error {
	r.OwnerName, r.OwnerLegalEntityID = strings.TrimSpace(r.OwnerName), strings.TrimSpace(r.OwnerLegalEntityID)
	r.ContractID, r.EvidenceRef = strings.TrimSpace(r.ContractID), strings.TrimSpace(r.EvidenceRef)
	switch {
	case r.OwnerName == "":
		return errors.New("owner_name is required")
	case !ipOwnershipBases[r.Basis]:
		return errors.New("basis must be ORIGINAL, ASSIGNMENT, MERGER, OPERATION_OF_LAW or OTHER")
	case !isDate(r.EffectiveFrom):
		return errors.New("effective_from must be a date (YYYY-MM-DD)")
	case r.EffectiveFrom > today:
		return errors.New("effective_from cannot be in the future: record a change when it has happened")
	case r.Basis == "ASSIGNMENT" && r.ContractID == "":
		return errors.New("contract_id is required for an ASSIGNMENT: it needs its executed instrument")
	case r.EvidenceRef == "":
		return ErrIPFactEvidenceRequired
	}
	return nil
}

// WithOwnershipEnds fills EffectiveTo and Current on a list ordered by effective_from.
func WithOwnershipEnds(list []IPOwnership) []IPOwnership {
	for i := range list {
		list[i].Current = i == len(list)-1
		if i+1 < len(list) {
			if next, err := time.Parse("2006-01-02", list[i+1].EffectiveFrom); err == nil {
				list[i].EffectiveTo = next.AddDate(0, 0, -1).Format("2006-01-02")
			}
		}
	}
	return list
}

// CurrentOwner is the owner of record from the history, or the asset's own legal entity when none is recorded.
func CurrentOwner(a *IPAsset, list []IPOwnership) IPCurrentOwner {
	if n := len(list); n > 0 {
		last := list[n-1]
		return IPCurrentOwner{OwnerName: last.OwnerName, OwnerLegalEntityID: last.OwnerLegalEntityID, Source: "OWNERSHIP_HISTORY", Since: last.EffectiveFrom}
	}
	return IPCurrentOwner{OwnerName: a.LegalEntityID, OwnerLegalEntityID: a.LegalEntityID, Source: "LEGAL_ENTITY_DEFAULT"}
}

// ---- classes ----

type IPClass struct {
	ClassID        string    `json:"class_id"`
	AssetID        string    `json:"asset_id"`
	Scheme         string    `json:"scheme"`
	ClassCode      string    `json:"class_code"`
	Description    string    `json:"description"`
	Status         string    `json:"status"`
	WithdrawnOn    string    `json:"withdrawn_on,omitempty"`
	WithdrawnBy    string    `json:"withdrawn_by,omitempty"`
	WithdrawReason string    `json:"withdraw_reason,omitempty"`
	CreatedBy      string    `json:"created_by"`
	CreatedAt      time.Time `json:"created_at"`
	// SchemeCheck is always NOT_CHECKED: the class code is checked for form, not against the classification itself.
	SchemeCheck string `json:"scheme_check"`
}

type AddIPClassRequest struct {
	Scheme      string `json:"scheme"`
	ClassCode   string `json:"class_code"`
	Description string `json:"description"`
}

type WithdrawIPClassRequest struct {
	WithdrawnOn string `json:"withdrawn_on,omitempty"`
	Reason      string `json:"reason"`
}

var (
	ipcRe     = regexp.MustCompile(`^[A-HY][0-9]{2}[A-Z]( ?[0-9]{1,4}/[0-9]{2,6})?$`)
	locarnoRe = regexp.MustCompile(`^([0-9]{1,2})(-[0-9]{2})?$`)
)

// schemeFor names the rights a classification scheme belongs to. OTHER applies to any.
var schemeFor = map[string]IPType{"NICE": "TRADEMARK", "LOCARNO": "DESIGN", "IPC": "PATENT", "CPC": "PATENT"}

func (r *AddIPClassRequest) Validate(t IPType) error {
	r.Scheme, r.ClassCode, r.Description = strings.ToUpper(strings.TrimSpace(r.Scheme)), strings.ToUpper(strings.TrimSpace(r.ClassCode)), strings.TrimSpace(r.Description)
	want, known := schemeFor[r.Scheme]
	if !known && r.Scheme != "OTHER" {
		return errors.New("scheme must be NICE, LOCARNO, IPC, CPC or OTHER")
	}
	if known && want != t {
		return errors.New("scheme " + r.Scheme + " applies to " + strings.ToLower(string(want)) + "s, not " + strings.ToLower(string(t)) + "s")
	}
	if r.Description == "" {
		return errors.New("description is required: a class is recorded with the goods, services or subject it covers")
	}
	switch r.Scheme {
	case "NICE":
		n, err := strconv.Atoi(r.ClassCode)
		if err != nil || n < 1 || n > 45 || strconv.Itoa(n) != r.ClassCode {
			return errors.New("a Nice class is a number from 1 to 45")
		}
	case "LOCARNO":
		m := locarnoRe.FindStringSubmatch(r.ClassCode)
		if m == nil {
			return errors.New("a Locarno class is a number from 1 to 32, optionally with a subclass such as 02-01")
		}
		if n, _ := strconv.Atoi(m[1]); n < 1 || n > 32 {
			return errors.New("a Locarno class is a number from 1 to 32, optionally with a subclass such as 02-01")
		}
	case "IPC", "CPC":
		if !ipcRe.MatchString(r.ClassCode) {
			return errors.New("an IPC or CPC symbol looks like G06F or G06F 17/30")
		}
	default:
		if r.ClassCode == "" || len(r.ClassCode) > 40 {
			return errors.New("class_code is required and at most 40 characters")
		}
	}
	return nil
}

func (r *WithdrawIPClassRequest) Validate(today string) error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required: a class is withdrawn for a stated reason")
	}
	if r.WithdrawnOn == "" {
		r.WithdrawnOn = today
	}
	if !isDate(r.WithdrawnOn) {
		return errors.New("withdrawn_on must be a date (YYYY-MM-DD)")
	}
	if r.WithdrawnOn > today {
		return errors.New("withdrawn_on cannot be in the future")
	}
	return nil
}

// ---- territories ----

type IPTerritory struct {
	TerritoryID string `json:"territory_id"`
	AssetID     string `json:"asset_id"`
	Territory   string `json:"territory"`
	Status      string `json:"status"`
	StatusOn    string `json:"status_on,omitempty"`
	ReferenceNo string `json:"reference_no,omitempty"`
	// CodeCheck is NOT_CHECKED: the code is checked for form only, not against jurisdiction-rules-svc.
	CodeCheck string     `json:"code_check"`
	// Origin is RECORDED (added through the register) or BACKFILL (derived from the asset's own jurisdiction field).
	Origin    string     `json:"origin"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

type AddIPTerritoryRequest struct {
	Territory string `json:"territory"`
	// Status is CLAIMED (default), FILED or GRANTED. FILED and GRANTED need a reference and the office's document.
	Status      string `json:"status,omitempty"`
	StatusOn    string `json:"status_on,omitempty"`
	ReferenceNo string `json:"reference_no,omitempty"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
	// CodeCheck is what jurisdiction-rules-svc said about Territory; the handler sets it, never the caller.
	CodeCheck string `json:"-"`
}

type RecordIPTerritoryStatusRequest struct {
	Status      string `json:"status"`
	StatusOn    string `json:"status_on,omitempty"`
	ReferenceNo string `json:"reference_no,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
}

var territoryStatuses = map[string]bool{"CLAIMED": true, "FILED": true, "GRANTED": true, "REFUSED": true, "LAPSED": true}

// territoryNext lists the statuses each status may move to.
var territoryNext = map[string][]string{
	"CLAIMED": {"FILED"},
	"FILED":   {"GRANTED", "REFUSED"},
	"GRANTED": {"LAPSED"},
}

// CanMoveTerritory reports whether from -> to is an allowed step.
func CanMoveTerritory(from, to string) bool {
	for _, n := range territoryNext[from] {
		if n == to {
			return true
		}
	}
	return false
}

func needsReference(status string) bool { return status == "FILED" || status == "GRANTED" }

func (r *AddIPTerritoryRequest) Validate(today string) error {
	r.Territory, r.Status = strings.ToUpper(strings.TrimSpace(r.Territory)), strings.ToUpper(strings.TrimSpace(r.Status))
	r.ReferenceNo, r.EvidenceRef = strings.TrimSpace(r.ReferenceNo), strings.TrimSpace(r.EvidenceRef)
	if !countryRe.MatchString(r.Territory) {
		return errors.New("territory must be a two-letter code such as GB or EU")
	}
	if r.Status == "" {
		r.Status = "CLAIMED"
	}
	if r.Status != "CLAIMED" && r.Status != "FILED" && r.Status != "GRANTED" {
		return errors.New("a territory is added as CLAIMED, FILED or GRANTED")
	}
	if needsReference(r.Status) {
		if r.ReferenceNo == "" {
			return errors.New("reference_no is required for a " + r.Status + " territory: the application or registration number")
		}
		if r.EvidenceRef == "" {
			return ErrIPFactEvidenceRequired
		}
		if r.StatusOn == "" {
			r.StatusOn = today
		}
	}
	if r.StatusOn != "" && !isDate(r.StatusOn) {
		return errors.New("status_on must be a date (YYYY-MM-DD)")
	}
	if r.StatusOn > today {
		return errors.New("status_on cannot be in the future")
	}
	return nil
}

func (r *RecordIPTerritoryStatusRequest) Validate(today string) error {
	r.Status = strings.ToUpper(strings.TrimSpace(r.Status))
	r.ReferenceNo, r.EvidenceRef = strings.TrimSpace(r.ReferenceNo), strings.TrimSpace(r.EvidenceRef)
	if !territoryStatuses[r.Status] || r.Status == "CLAIMED" {
		return errors.New("status must be FILED, GRANTED, REFUSED or LAPSED")
	}
	if needsReference(r.Status) && r.ReferenceNo == "" {
		return errors.New("reference_no is required for a " + r.Status + " territory: the application or registration number")
	}
	if r.EvidenceRef == "" {
		return ErrIPFactEvidenceRequired
	}
	if r.StatusOn == "" {
		r.StatusOn = today
	}
	if !isDate(r.StatusOn) {
		return errors.New("status_on must be a date (YYYY-MM-DD)")
	}
	if r.StatusOn > today {
		return errors.New("status_on cannot be in the future")
	}
	return nil
}

// ---- encumbrances ----

type IPEncumbrance struct {
	EncumbranceID string `json:"encumbrance_id"`
	AssetID       string `json:"asset_id"`
	Kind          string `json:"kind"`
	HolderName    string `json:"holder_name"`
	Description   string `json:"description,omitempty"`
	GrantedOn     string `json:"granted_on"`
	ContractID    string `json:"contract_id,omitempty"`
	EvidenceRef   string `json:"evidence_ref"`
	// OfficeRegisterCheck is always NOT_CHECKED: whether the interest is recorded at an office or security register
	// is not looked up.
	OfficeRegisterCheck string    `json:"office_register_check"`
	Status              string    `json:"status"`
	ReleasedOn          string    `json:"released_on,omitempty"`
	ReleasedBy          string    `json:"released_by,omitempty"`
	ReleaseReason       string    `json:"release_reason,omitempty"`
	ReleaseEvidenceRef  string    `json:"release_evidence_ref,omitempty"`
	CreatedBy           string    `json:"created_by"`
	CreatedAt           time.Time `json:"created_at"`
	// AssetTitle is filled on the register-wide list.
	AssetTitle string `json:"asset_title,omitempty"`
}

type AddIPEncumbranceRequest struct {
	Kind        string `json:"kind"`
	HolderName  string `json:"holder_name"`
	Description string `json:"description,omitempty"`
	GrantedOn   string `json:"granted_on"`
	// ContractID is the instrument that creates the encumbrance, when there is one. If named it must be executed.
	ContractID  string `json:"contract_id,omitempty"`
	EvidenceRef string `json:"evidence_ref"`
}

type ReleaseIPEncumbranceRequest struct {
	ReleasedOn  string `json:"released_on,omitempty"`
	Reason      string `json:"reason"`
	EvidenceRef string `json:"evidence_ref"`
}

var ipEncumbranceKinds = map[string]bool{"SECURITY_INTEREST": true, "CHARGE": true, "LIEN": true, "PLEDGE": true, "COVENANT": true, "OTHER": true}

func (r *AddIPEncumbranceRequest) Validate(today string) error {
	r.Kind, r.HolderName = strings.ToUpper(strings.TrimSpace(r.Kind)), strings.TrimSpace(r.HolderName)
	r.Description, r.ContractID, r.EvidenceRef = strings.TrimSpace(r.Description), strings.TrimSpace(r.ContractID), strings.TrimSpace(r.EvidenceRef)
	switch {
	case !ipEncumbranceKinds[r.Kind]:
		return errors.New("kind must be SECURITY_INTEREST, CHARGE, LIEN, PLEDGE, COVENANT or OTHER")
	case r.HolderName == "":
		return errors.New("holder_name is required: an encumbrance names who holds it")
	case !isDate(r.GrantedOn):
		return errors.New("granted_on must be a date (YYYY-MM-DD)")
	case r.GrantedOn > today:
		return errors.New("granted_on cannot be in the future")
	case r.EvidenceRef == "":
		return ErrIPFactEvidenceRequired
	}
	return nil
}

func (r *ReleaseIPEncumbranceRequest) Validate(today string) error {
	r.Reason, r.EvidenceRef = strings.TrimSpace(r.Reason), strings.TrimSpace(r.EvidenceRef)
	if r.Reason == "" {
		return errors.New("reason is required: an encumbrance is released for a stated reason")
	}
	if r.EvidenceRef == "" {
		return ErrIPFactEvidenceRequired
	}
	if r.ReleasedOn == "" {
		r.ReleasedOn = today
	}
	if !isDate(r.ReleasedOn) {
		return errors.New("released_on must be a date (YYYY-MM-DD)")
	}
	if r.ReleasedOn > today {
		return errors.New("released_on cannot be in the future")
	}
	return nil
}

// InvalidIPFact is a request the store refused because of the asset's current state (for example a priority date after
// the filing date). It is the caller's mistake, so it is answered 400 and not 500.
type InvalidIPFact string

func (e InvalidIPFact) Error() string { return string(e) }
