package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-11 renewal lead time. How many days ahead of an IP right's expiry date the renewal notice is sent is the
// tenant's own policy, set per legal entity and optionally per jurisdiction. It is not a statutory period: those
// belong to jurisdiction-rules-svc and are not stored here.

const (
	// DefaultIPRenewalLeadDays applies when a legal entity has set no profile. A notice that used it says so
	// (IPLeadSourceServiceDefault); it is never presented as a configured value.
	DefaultIPRenewalLeadDays = 90
	MaxIPRenewalLeadDays     = 365
	// AnyIPJurisdiction is the entity-wide profile, used for an asset whose jurisdiction has no profile of its own.
	AnyIPJurisdiction = "*"

	IPLeadSourceProfile        = "PROFILE"
	IPLeadSourceServiceDefault = "SERVICE_DEFAULT"

	// IPJurisdictionNotChecked: the code is carried as given and has not been asked of jurisdiction-rules-svc.
	IPJurisdictionNotChecked = "NOT_CHECKED"
)

var ErrIPLeadProfileInvalid = errors.New("invalid lead profile")

// IPLeadProfile is one version of a lead-time setting. Versions are append-only.
type IPLeadProfile struct {
	ProfileID         string    `json:"profile_id"`
	TenantID          string    `json:"tenant_id"`
	LegalEntityID     string    `json:"legal_entity_id"`
	JurisdictionID    string    `json:"jurisdiction_id"`
	Version           int       `json:"version"`
	RenewalLeadDays   int       `json:"renewal_lead_days"`
	Reason            string    `json:"reason"`
	JurisdictionCheck string    `json:"jurisdiction_check"`
	SetBy             string    `json:"set_by"`
	SetAt             time.Time `json:"set_at"`
}

// SetIPLeadProfileRequest sets the next version of a profile.
type SetIPLeadProfileRequest struct {
	LegalEntityID   string `json:"legal_entity_id"`
	JurisdictionID  string `json:"jurisdiction_id"`
	RenewalLeadDays int    `json:"renewal_lead_days"`
	Reason          string `json:"reason"`
	// JurisdictionCheck is what jurisdiction-rules-svc said about JurisdictionID; the handler sets it, never the caller.
	JurisdictionCheck string `json:"-"`
}

// Validate normalises the request in place.
func (r *SetIPLeadProfileRequest) Validate() error {
	r.LegalEntityID = strings.TrimSpace(r.LegalEntityID)
	r.JurisdictionID = strings.TrimSpace(r.JurisdictionID)
	r.Reason = strings.TrimSpace(r.Reason)
	switch {
	case r.LegalEntityID == "":
		return errors.New("legal_entity_id is required")
	case r.JurisdictionID == "":
		return errors.New("jurisdiction_id is required (use \"*\" for the whole entity)")
	case r.RenewalLeadDays < 1 || r.RenewalLeadDays > MaxIPRenewalLeadDays:
		return errors.New("renewal_lead_days must be between 1 and 365")
	case r.Reason == "":
		return errors.New("reason is required")
	}
	return nil
}
