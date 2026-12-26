package domain

import "time"

// Board resolution verification results (ZS-LEG-DEC-083 D11). Only VERIFIED may satisfy a live reliance on a board
// resolution; the others are never treated as verified.
const (
	BoardResolutionVerified      = "VERIFIED"
	BoardResolutionUnverified    = "UNVERIFIED"
	BoardResolutionNotConnected  = "NOT_CONNECTED"
	BoardResolutionNotConfigured = "NOT_CONFIGURED"

	// CodeBoardResolutionUnverified is the stable 422 reason when REQUIRE_VERIFIED_BOARD_RESOLUTION is on and the
	// stated resolution is not VERIFIED.
	CodeBoardResolutionUnverified = "board_resolution_unverified"
)

// BoardResolutionVerification is the stored result of resolving a stated board resolution reference through
// board-resolutions-svc, with the revision seen. ScopeCheck is NOT_CHECKED: a signing authority profile carries no
// resolution scope to compare with, and no scope is invented.
type BoardResolutionVerification struct {
	Result         string    `json:"result"`
	ResolutionRef  string    `json:"resolution_ref"`
	ResolutionID   string    `json:"resolution_id,omitempty"`
	RowVersion     *int64    `json:"row_version,omitempty"`
	TextVersion    *int      `json:"text_version,omitempty"`
	ContentDigest  string    `json:"content_digest,omitempty"`
	Status         string    `json:"status,omitempty"`
	EffectiveState string    `json:"effective_state,omitempty"`
	SupersededBy   string    `json:"superseded_by,omitempty"`
	Category       string    `json:"category,omitempty"`
	ProofVaultID   string    `json:"proof_vault_id,omitempty"`
	ProofReference string    `json:"proof_reference,omitempty"`
	ScopeCheck     string    `json:"scope_check"`
	Reasons        []string  `json:"reasons"`
	CheckedAt      time.Time `json:"checked_at"`
}
