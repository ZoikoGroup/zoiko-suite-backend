package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-02 term-ending notice lead. How many days before an appointment's scheduled end of term a notice is sent is the
// tenant's own policy, set per legal entity. It is opt-in: with no profile no early notice is sent. It is a notice
// preference and never a statutory period.

const MaxTermNoticeLeadDays = 365

// OfficerLeadProfile is one version of an entity's term-notice lead. Versions are append-only.
type OfficerLeadProfile struct {
	ProfileID          string    `json:"profile_id"`
	TenantID           string    `json:"tenant_id"`
	LegalEntityID      string    `json:"legal_entity_id"`
	Version            int       `json:"version"`
	TermNoticeLeadDays int       `json:"term_notice_lead_days"`
	Reason             string    `json:"reason"`
	SetBy              string    `json:"set_by"`
	SetAt              time.Time `json:"set_at"`
}

// SetOfficerLeadRequest sets the next version of an entity's profile.
type SetOfficerLeadRequest struct {
	LegalEntityID      string `json:"legal_entity_id"`
	TermNoticeLeadDays int    `json:"term_notice_lead_days"`
	Reason             string `json:"reason"`
}

// Validate normalises the request in place.
func (r *SetOfficerLeadRequest) Validate() error {
	r.LegalEntityID = strings.TrimSpace(r.LegalEntityID)
	r.Reason = strings.TrimSpace(r.Reason)
	switch {
	case r.LegalEntityID == "":
		return errors.New("legal_entity_id is required")
	case r.TermNoticeLeadDays < 1 || r.TermNoticeLeadDays > MaxTermNoticeLeadDays:
		return errors.New("term_notice_lead_days must be between 1 and 365")
	case r.Reason == "":
		return errors.New("reason is required")
	}
	return nil
}
