package domain

import "time"

// Register view for the Privacy & Consent console (Dashboard 27, "Rights Requests").
//
// Everything here is derived from rows this service already owns. What it does NOT
// carry is stated rather than faked:
//   - Deadlines are not modelled. ZS-SVC-W-001 §14.1 gives deadlines to workflow-svc and
//     the console spec forbids a hard-coded global due date, so DeadlineState is always
//     DeadlineNotConfigured and no due date is returned.
//   - Source coverage has a numerator only (manifests attached). The number of systems a
//     case should have been discovered in is not known here, so there is no denominator
//     and no "complete" claim.

// DeadlineNotConfigured is the only deadline state this service can honestly report.
const DeadlineNotConfigured = "NOT_CONFIGURED"

// RegisterFilter selects register rows. Zero values mean "no filter".
type RegisterFilter struct {
	Status        RequestStatus
	RightFamily   RightFamily
	Jurisdiction  string
	IdentityState string // VERIFIED | UNVERIFIED
	OpenOnly      bool
	Limit         int
	// After is the keyset cursor: rows strictly older than (CreatedAt, RequestID).
	AfterCreatedAt *time.Time
	AfterRequestID string
}

// RegisterEntry is one row of the register. subject_ref is already a reference, not an
// identifier; no other personal data is added.
type RegisterEntry struct {
	RightsRequest
	DiscoveryManifestCount int    `json:"discovery_manifest_count"`
	DeadlineState          string `json:"deadline_state"`
	// OpenAgeDays is whole days since receipt for an open case, nil once closed.
	OpenAgeDays *int `json:"open_age_days"`
}

// RegisterPage is one page plus the cursor for the next, empty when there is none.
type RegisterPage struct {
	Data       []RegisterEntry `json:"data"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

// RegisterSummary counts the caller's tenant, unfiltered. Each counter is a count of
// what exists and none is derived from another.
type RegisterSummary struct {
	AsOf                time.Time      `json:"as_of"`
	Total               int            `json:"total_requests"`
	Open                int            `json:"open_requests"`
	Closed              int            `json:"closed_requests"`
	OpenUnverified      int            `json:"open_identity_unverified"`
	OpenNoManifest      int            `json:"open_without_discovery_manifest"`
	ByRightFamily       map[string]int `json:"open_by_right_family"`
	ClosedByOutcome     map[string]int `json:"closed_by_outcome"`
	DeadlineState       string         `json:"deadline_state"`
	DeadlineStateReason string         `json:"deadline_state_reason"`
}
