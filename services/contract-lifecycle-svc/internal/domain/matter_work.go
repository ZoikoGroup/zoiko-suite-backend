package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// LEG-09 matter parties, workstreams (strategy) and legal spend links.
//
// A party is a reference: nothing here checks who the referenced organisation or person is, so identity is carried
// as UNVERIFIED. A spend link is a reference to a budget, purchase order or AP invoice with the amount as recorded:
// spend approval belongs to AP and finance, so nothing here approves or checks it.

var (
	ErrMatterPartyNotFound = errors.New("matter party not found")
	ErrMatterPartyEnded    = errors.New("matter party is already ended")
	ErrWorkstreamNotFound  = errors.New("matter workstream not found")
	ErrWorkstreamStep      = errors.New("the workstream cannot move to that status from its current one")
	ErrSpendLinkNotFound   = errors.New("matter spend link not found")
	ErrSpendLinkEnded      = errors.New("matter spend link is already ended")
)

const (
	// IdentityUnverified is the only identity marker: no party or identity service is consulted.
	IdentityUnverified = "UNVERIFIED"
	// SpendNotChecked is the only spend verification marker: the reference is not read from its owning service.
	SpendNotChecked = "NOT_CHECKED"
)

var partyTypes = map[string]bool{"ORGANISATION": true, "INDIVIDUAL": true}

var partyRoles = map[string]bool{"CLIENT": true, "COUNTERPARTY": true, "CLAIMANT": true, "DEFENDANT": true,
	"RESPONDENT": true, "APPLICANT": true, "REGULATOR": true, "WITNESS": true, "THIRD_PARTY": true, "OTHER": true}

var spendKinds = map[string]bool{"BUDGET": true, "PURCHASE_ORDER": true, "AP_INVOICE": true}

type MatterParty struct {
	PartyID     string `json:"party_id"`
	MatterID    string `json:"matter_id"`
	PartyType   string `json:"party_type"`
	Role        string `json:"role"`
	DisplayName string `json:"display_name"`
	// PartyRef is the organisation, counterparty or person id as given. Empty when only a name was recorded.
	PartyRef             string     `json:"party_ref,omitempty"`
	IdentityVerification string     `json:"identity_verification"`
	AddedBy              string     `json:"added_by"`
	AddedAt              time.Time  `json:"added_at"`
	EndedOn              string     `json:"ended_on,omitempty"`
	EndedBy              string     `json:"ended_by,omitempty"`
	EndedAt              *time.Time `json:"ended_at,omitempty"`
	EndReason            string     `json:"end_reason,omitempty"`
}

type WorkstreamStatus string

const (
	WorkstreamPlanned   WorkstreamStatus = "PLANNED"
	WorkstreamActive    WorkstreamStatus = "ACTIVE"
	WorkstreamBlocked   WorkstreamStatus = "BLOCKED"
	WorkstreamCompleted WorkstreamStatus = "COMPLETED"
	WorkstreamAbandoned WorkstreamStatus = "ABANDONED"
)

// workstreamSteps lists where each status may go. COMPLETED and ABANDONED are final.
var workstreamSteps = map[WorkstreamStatus][]WorkstreamStatus{
	WorkstreamPlanned: {WorkstreamActive, WorkstreamAbandoned},
	WorkstreamActive:  {WorkstreamBlocked, WorkstreamCompleted, WorkstreamAbandoned},
	WorkstreamBlocked: {WorkstreamActive, WorkstreamAbandoned},
}

// CanMoveTo reports whether a workstream may move from this status to another.
func (s WorkstreamStatus) CanMoveTo(to WorkstreamStatus) bool {
	for _, n := range workstreamSteps[s] {
		if n == to {
			return true
		}
	}
	return false
}

type WorkstreamNote struct {
	NoteID  string    `json:"note_id"`
	Body    string    `json:"body"`
	AddedBy string    `json:"added_by"`
	AddedAt time.Time `json:"added_at"`
}

type WorkstreamChange struct {
	FromStatus WorkstreamStatus `json:"from_status,omitempty"`
	ToStatus   WorkstreamStatus `json:"to_status"`
	Reason     string           `json:"reason,omitempty"`
	ChangedBy  string           `json:"changed_by"`
	ChangedAt  time.Time        `json:"changed_at"`
}

// Workstream is strategy content: it is served only to the matter's access list.
type Workstream struct {
	WorkstreamID     string             `json:"workstream_id"`
	MatterID         string             `json:"matter_id"`
	Title            string             `json:"title"`
	Strategy         string             `json:"strategy,omitempty"`
	OwnerPrincipalID string             `json:"owner_principal_id"`
	Status           WorkstreamStatus   `json:"status"`
	CreatedBy        string             `json:"created_by"`
	CreatedAt        time.Time          `json:"created_at"`
	UpdatedAt        time.Time          `json:"updated_at"`
	Notes            []WorkstreamNote   `json:"notes"`
	History          []WorkstreamChange `json:"history"`
}

type SpendLink struct {
	LinkID      string `json:"link_id"`
	MatterID    string `json:"matter_id"`
	Kind        string `json:"kind"`
	Reference   string `json:"reference"`
	Amount      string `json:"amount"`
	Currency    string `json:"currency"`
	Description string `json:"description,omitempty"`
	// Verification is NOT_CHECKED: the reference and amount are as recorded here, not read from AP or procurement.
	Verification string     `json:"verification"`
	AddedBy      string     `json:"added_by"`
	AddedAt      time.Time  `json:"added_at"`
	EndedBy      string     `json:"ended_by,omitempty"`
	EndedAt      *time.Time `json:"ended_at,omitempty"`
	EndReason    string     `json:"end_reason,omitempty"`
}

type AddMatterPartyRequest struct {
	PartyType   string `json:"party_type"`
	Role        string `json:"role"`
	DisplayName string `json:"display_name"`
	PartyRef    string `json:"party_ref,omitempty"`
}

func (r *AddMatterPartyRequest) Validate() error {
	r.DisplayName, r.PartyRef = strings.TrimSpace(r.DisplayName), strings.TrimSpace(r.PartyRef)
	switch {
	case !partyTypes[r.PartyType]:
		return errors.New("party_type must be ORGANISATION or INDIVIDUAL")
	case !partyRoles[r.Role]:
		return errors.New("role must be CLIENT, COUNTERPARTY, CLAIMANT, DEFENDANT, RESPONDENT, APPLICANT, REGULATOR, WITNESS, THIRD_PARTY or OTHER")
	case r.DisplayName == "" || len(r.DisplayName) > 200:
		return errors.New("display_name is required (at most 200 characters)")
	}
	return nil
}

type EndMatterPartyRequest struct {
	EndedOn string `json:"ended_on,omitempty"`
	Reason  string `json:"reason"`
}

func (r *EndMatterPartyRequest) Validate(today string) error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	if r.EndedOn == "" {
		r.EndedOn = today
	}
	if !isDate(r.EndedOn) || r.EndedOn > today {
		return errors.New("ended_on must be a date (YYYY-MM-DD), not in the future")
	}
	return nil
}

type AddWorkstreamRequest struct {
	Title            string `json:"title"`
	Strategy         string `json:"strategy,omitempty"`
	OwnerPrincipalID string `json:"owner_principal_id"`
}

func (r *AddWorkstreamRequest) Validate() error {
	r.Title, r.Strategy, r.OwnerPrincipalID = strings.TrimSpace(r.Title), strings.TrimSpace(r.Strategy), strings.TrimSpace(r.OwnerPrincipalID)
	if r.Title == "" || len(r.Title) > 200 {
		return errors.New("title is required (at most 200 characters)")
	}
	if r.OwnerPrincipalID == "" {
		return errors.New("owner_principal_id is required: a workstream has a named owner")
	}
	return nil
}

type WorkstreamStatusRequest struct {
	Status WorkstreamStatus `json:"status"`
	Reason string           `json:"reason"`
}

func (r *WorkstreamStatusRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	switch r.Status {
	case WorkstreamActive, WorkstreamBlocked, WorkstreamCompleted, WorkstreamAbandoned:
	default:
		return errors.New("status must be ACTIVE, BLOCKED, COMPLETED or ABANDONED")
	}
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	return nil
}

type WorkstreamNoteRequest struct {
	Body string `json:"body"`
}

func (r *WorkstreamNoteRequest) Validate() error {
	r.Body = strings.TrimSpace(r.Body)
	if r.Body == "" {
		return errors.New("body is required")
	}
	return nil
}

type AddSpendLinkRequest struct {
	Kind        string `json:"kind"`
	Reference   string `json:"reference"`
	Amount      string `json:"amount"`
	Currency    string `json:"currency"`
	Description string `json:"description,omitempty"`
}

func (r *AddSpendLinkRequest) Validate() error {
	r.Reference, r.Description = strings.TrimSpace(r.Reference), strings.TrimSpace(r.Description)
	r.Currency = strings.ToUpper(strings.TrimSpace(r.Currency))
	if !spendKinds[r.Kind] {
		return errors.New("kind must be BUDGET, PURCHASE_ORDER or AP_INVOICE")
	}
	if r.Reference == "" {
		return errors.New("reference is required")
	}
	amount, ok := parseAmount(r.Amount)
	if !ok {
		return errors.New("amount must be a positive number with at most two decimal places")
	}
	r.Amount = amount
	if !currencyRe.MatchString(r.Currency) {
		return errors.New("currency must be a three-letter code such as GBP")
	}
	return nil
}

// CloseBlockers says which unresolved things refuse the closing of a matter. What the service has always done is
// DefaultCloseBlockers: open deadlines and outstanding holds.
type CloseBlockers struct {
	Deadlines   bool
	Holds       bool
	Workstreams bool
}

func DefaultCloseBlockers() CloseBlockers { return CloseBlockers{Deadlines: true, Holds: true} }

// ParseCloseBlockers reads LEGAL_MATTER_CLOSE_BLOCKERS: a comma-separated list of deadlines, holds and
// Outstanding holds always block, whatever is listed: closing a matter must not relax a hold restriction.
// workstreams, or "none". Empty means the default. An unknown word is an error, never silently ignored.
func ParseCloseBlockers(s string) (CloseBlockers, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "":
		return DefaultCloseBlockers(), nil
	case "none":
		return CloseBlockers{Holds: true}, nil
	}
	b := CloseBlockers{Holds: true}
	for _, w := range strings.Split(s, ",") {
		switch strings.TrimSpace(w) {
		case "deadlines":
			b.Deadlines = true
		case "holds":
		case "workstreams":
			b.Workstreams = true
		default:
			return CloseBlockers{}, fmt.Errorf("LEGAL_MATTER_CLOSE_BLOCKERS: unknown value %q (use deadlines, holds, workstreams or none)", w)
		}
	}
	return b, nil
}
