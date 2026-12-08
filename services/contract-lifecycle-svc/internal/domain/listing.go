package domain

import "time"

// Pagination bounds for GET /v1/contracts.
const (
	DefaultListLimit = 50
	MaxListLimit     = 200
)

// ContractFilter narrows GET /v1/contracts. Zero values mean "no filter".
type ContractFilter struct {
	LegalEntityID   string
	Statuses        []ContractStatus
	SignatureStatus []SignatureStatus
	ContractType    ContractType
	// Jurisdiction is an exact (normalised) match on the governing-law code.
	Jurisdiction string
	// Query matches title or counterparty name, case-insensitively.
	Query string
	// RenewalWithinDays keeps contracts whose effective_to falls between today
	// and today+N days (inclusive) and which are not in a final status.
	RenewalWithinDays int
	// HasOpenDeviations keeps contracts with at least one OPEN or REJECTED deviation.
	HasOpenDeviations bool
	Limit             int
	Offset            int
	// Now is injectable for tests; zero means time.Now().
	Now time.Time
}

// ContractSummary is the aggregate behind the Legal & Contracts KPI tiles.
// Every count is scoped to the tenant (and legal entity, when given).
type ContractSummary struct {
	Total             int                     `json:"total"`
	ByStatus          map[ContractStatus]int  `json:"by_status"`
	BySignatureStatus map[SignatureStatus]int `json:"by_signature_status"`
	AwaitingReview    int                     `json:"awaiting_review"`
	PendingSignatures int                     `json:"pending_signatures"`
	// RenewalsDue is contracts, not final, expiring within RenewalWindowDays.
	RenewalsDue        int       `json:"renewals_due"`
	RenewalWindowDays  int       `json:"renewal_window_days"`
	WithOpenDeviations int       `json:"with_open_deviations"`
	ExpiredNotMarked   int       `json:"expired_not_marked"`
	AsOf               time.Time `json:"as_of"`
}

// DefaultRenewalWindowDays is the window used when none is given.
const DefaultRenewalWindowDays = 90
