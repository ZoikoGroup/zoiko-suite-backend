package domain

import "time"

// Pagination bounds for GET /v1/obligations.
const (
	DefaultListLimit = 50
	MaxListLimit     = 200
)

// DefaultDueWindowDays is the "due soon" window when none is given.
const DefaultDueWindowDays = 30

// DateLayout is the wire format of due_date.
const DateLayout = "2006-01-02"

// ObligationFilter narrows GET /v1/obligations. Zero values mean "no filter".
type ObligationFilter struct {
	LegalEntityID string
	Statuses      []ObligationStatus
	SourceType    string
	// SourceID is the contract (or clause) the obligation was extracted from.
	SourceID  string
	RiskLevel RiskLevel
	// DueBefore and DueAfter bound due_date inclusively; "YYYY-MM-DD".
	DueBefore string
	DueAfter  string
	// Overdue keeps obligations past their due date that are not final.
	Overdue bool
	// OpenOnly keeps obligations that are not final.
	OpenOnly bool
	Limit    int
	Offset   int
	// Now is injectable for tests; zero means time.Now().
	Now time.Time
}

// ObligationSummary is the aggregate behind the obligations tiles.
type ObligationSummary struct {
	Total    int                      `json:"total"`
	ByStatus map[ObligationStatus]int `json:"by_status"`
	// The counts below cover open (non-final) obligations only.
	Open             int               `json:"open"`
	Overdue          int               `json:"overdue"`
	DueSoon          int               `json:"due_soon"`
	DueWindowDays    int               `json:"due_window_days"`
	OpenByRisk       map[RiskLevel]int `json:"open_by_risk"`
	AwaitingValidate int               `json:"awaiting_validation"`
	AsOf             time.Time         `json:"as_of"`
}

// SourceRollup is one source's (typically one contract's) obligation position.
type SourceRollup struct {
	SourceType string `json:"source_type"`
	SourceID   string `json:"source_id"`
	Total      int    `json:"total"`
	Open       int    `json:"open"`
	Overdue    int    `json:"overdue"`
	// NextDueDate is the earliest due date among open obligations, if any.
	NextDueDate *string `json:"next_due_date,omitempty"`
	// HighestOpenRisk is the highest risk level among open obligations, if any.
	HighestOpenRisk *RiskLevel `json:"highest_open_risk,omitempty"`
}

// Valid reports whether the level is a known risk level.
func (r RiskLevel) Valid() bool {
	switch r {
	case RiskLevelLow, RiskLevelMedium, RiskLevelHigh, RiskLevelCritical:
		return true
	}
	return false
}

// Valid reports whether the status is a known obligation status.
func (s ObligationStatus) Valid() bool {
	switch s {
	case ObligationStatusCandidate, ObligationStatusPlanned, ObligationStatusActive, ObligationStatusDue,
		ObligationStatusInProgress, ObligationStatusSatisfied, ObligationStatusWaived, ObligationStatusBreached,
		ObligationStatusDisputed, ObligationStatusSuperseded:
		return true
	}
	return false
}
