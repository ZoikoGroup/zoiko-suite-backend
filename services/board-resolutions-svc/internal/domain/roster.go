package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Roster provenance markers. MarkerNotChecked (lifecycle.go) is the status of a failed register read.
const (
	// MarkerRegisterSourced labels a frozen roster whose membership was read from the corporate registers
	// (corporate-actions-svc). The person -> principal identity mapping is still UNVERIFIED (see IdentityMapping).
	MarkerRegisterSourced = "REGISTER_SOURCED"
	// MarkerNotConfigured is the roster-sync status when CORPORATE_ACTIONS_URL is unset: no register is wired in.
	MarkerNotConfigured = "NOT_CONFIGURED"

	RosterStatusRegister   = "REGISTER"
	RosterStatusNotChecked = MarkerNotChecked
	RosterSourceRegister   = "REGISTER"

	// RosterIncludeDirectors reads the directors who held office on the as-of date (LEG-02 officer register).
	RosterIncludeDirectors = "DIRECTORS"
	// RosterIncludeVotingHolders reads holders of voting share classes on the as-of date (LEG-03 share register).
	RosterIncludeVotingHolders = "VOTING_SHAREHOLDERS"

	CapacityDirector    = "DIRECTOR"
	CapacityShareholder = "SHAREHOLDER"

	// IdentityMappingUnverified: the register's person_id / holder_id is used as the voter principal id; no
	// person -> principal mapping exists to prove they are the same party.
	IdentityMappingUnverified = "UNVERIFIED"

	// MaxRosterSnapshotAge bounds how old a register snapshot may be when it is frozen at OpenVoting.
	MaxRosterSnapshotAge = 24 * time.Hour
)

var (
	// ErrRosterSyncNotAllowed: the roster can only be synced while the resolution is still DRAFT or PROPOSED.
	ErrRosterSyncNotAllowed = errors.New("the voter roster can only be synced before voting opens")
	// ErrRosterSnapshotNotFound: the named snapshot is not a snapshot of this resolution.
	ErrRosterSnapshotNotFound = errors.New("roster snapshot not found for this resolution")
	// ErrRosterSnapshotUnusable: the snapshot did not come from a successful register read, is stale, or is for another entity.
	ErrRosterSnapshotUnusable = errors.New("roster snapshot cannot be used to open voting")
	// ErrRosterInputConflict: a register snapshot and a caller-asserted roster were both supplied.
	ErrRosterInputConflict = errors.New("roster_snapshot_id cannot be combined with voter_principal_ids or as_of")
	// ErrInvalidRosterInclude: an unknown include value.
	ErrInvalidRosterInclude = errors.New("include must be a list of DIRECTORS and/or VOTING_SHAREHOLDERS")
)

// RosterEntry is one party the register says may vote.
type RosterEntry struct {
	VoterID  string `json:"voter_id"`
	Capacity string `json:"capacity"`
	// SourceRef is the register row it came from (appointment_id or share_class_id).
	SourceRef string `json:"source_ref,omitempty"`
	// Quantity is the holding in a voting class (shareholders only).
	Quantity *int64 `json:"quantity,omitempty"`
}

// RosterSnapshot is one append-only attempt to read the voter population from the registers.
type RosterSnapshot struct {
	SnapshotID    string   `json:"snapshot_id"`
	TenantID      string   `json:"tenant_id,omitempty"`
	ResolutionID  string   `json:"resolution_id"`
	LegalEntityID string   `json:"legal_entity_id"`
	Status        string   `json:"status"` // REGISTER or NOT_CHECKED
	Source        string   `json:"source"`
	Include       []string `json:"include"`
	AsOf          string   `json:"as_of"`
	// FetchedAt is when this service read the register.
	FetchedAt time.Time `json:"fetched_at"`
	FetchedBy string    `json:"fetched_by"`
	// SourceVersion is the register's own version marker (ETag) when it sends one, else empty.
	SourceVersion string `json:"source_version,omitempty"`
	// SourceHash is the sha256 of the raw register responses; RosterHash the sha256 of the sorted entries.
	SourceHash      string        `json:"source_hash,omitempty"`
	RosterHash      string        `json:"roster_hash,omitempty"`
	IdentityMapping string        `json:"identity_mapping"`
	FailureReason   string        `json:"failure_reason,omitempty"`
	Entries         []RosterEntry `json:"entries"`
}

// VoterIDs are the distinct voter ids of the snapshot, sorted.
func (s *RosterSnapshot) VoterIDs() []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range s.Entries {
		if e.VoterID != "" && !seen[e.VoterID] {
			seen[e.VoterID] = true
			out = append(out, e.VoterID)
		}
	}
	sort.Strings(out)
	return out
}

// RosterSyncRequest is the optional body of POST /v1/resolutions/{id}/roster-sync.
type RosterSyncRequest struct {
	// Include selects the registers: DIRECTORS (default) and/or VOTING_SHAREHOLDERS.
	Include []string `json:"include,omitempty"`
	// AsOf is the date the population is read as of (YYYY-MM-DD); defaults to today (UTC).
	AsOf string `json:"as_of,omitempty"`
}

// NormalizeInclude validates and de-duplicates the register selection; empty means DIRECTORS.
func NormalizeInclude(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{RosterIncludeDirectors}, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, v := range in {
		switch v {
		case RosterIncludeDirectors, RosterIncludeVotingHolders:
		default:
			return nil, ErrInvalidRosterInclude
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out, nil
}

// HashEntries is the sha256 (hex) of the entries in a canonical order, so equal populations hash equally.
func HashEntries(entries []RosterEntry) string {
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		q := ""
		if e.Quantity != nil {
			q = strconv.FormatInt(*e.Quantity, 10)
		}
		lines = append(lines, strings.Join([]string{e.VoterID, e.Capacity, e.SourceRef, q}, "|"))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}
