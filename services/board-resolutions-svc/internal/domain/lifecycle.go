package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// LEG-04 spec audit: the parts of the section 6 lifecycle, commands and evidence that were missing.

var (
	// ErrTextLocked: the text of a resolution can only change while it is Draft, Proposed or Open.
	ErrTextLocked = errors.New("resolution text is locked once voting has closed")
	// ErrTextChanged: the stored text no longer matches the digest frozen when the resolution was proposed.
	ErrTextChanged = errors.New("resolution text no longer matches its frozen digest")
	// ErrNotDraft: Propose only moves a Draft resolution.
	ErrNotDraft = errors.New("only a draft resolution can be proposed")
	// ErrWrongMode: a vote belongs to a meeting resolution, a consent to a written-consent resolution.
	ErrWrongMode = errors.New("this resolution is decided by the other method (vote versus written consent)")
	// ErrNotDecided: minutes are approved on, and archiving follows, a decided resolution.
	ErrNotDecided = errors.New("resolution has not been decided")
	// ErrNotPassedForExecution: only a passed resolution is executed.
	ErrNotPassedForExecution = errors.New("only a passed resolution can be executed")
	// ErrMinutesAlreadyApproved: approved minutes are evidence, approved once.
	ErrMinutesAlreadyApproved = errors.New("minutes were already approved for this resolution")
	// ErrNotArchivable: only a failed, executed or superseded resolution is archived.
	ErrNotArchivable = errors.New("only a failed, executed or superseded resolution can be archived")
	// ErrInvalidSupersession: the replacing resolution must be another passed or executed resolution of the same entity.
	ErrInvalidSupersession = errors.New("superseded_by must be a different passed or executed resolution of the same legal entity")
	// ErrNotOnRoster is used for conflict declarations by someone outside the frozen roster.
	ErrReasonRequired = errors.New("a reason is required")
)

// Resolution modes: a resolution is decided either at a meeting (votes) or by written consent.
const (
	ModeMeeting        = "MEETING"
	ModeWrittenConsent = "WRITTEN_CONSENT"
)

// Verification markers. A value this service cannot verify is labelled, never presented as fact.
const (
	MarkerUnverified    = "UNVERIFIED"
	MarkerNotChecked    = "NOT_CHECKED"
	MarkerNotEvaluated  = "NOT_EVALUATED"
	EffectiveEffective  = "EFFECTIVE"
	EffectivePending    = "PENDING_EFFECTIVE_DATE"
	EffectiveExpired    = "EXPIRED"
	EffectiveNotYetExec = "NOT_EXECUTED"
)

// ContentDigest is the SHA-256 (hex) of the resolution text, the same value Postgres computes in migration 000006.
func ContentDigest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// ResolutionLifecycle carries the lifecycle evidence added after the original schema.
type ResolutionLifecycle struct {
	Mode               string     `json:"mode"`
	ContentDigest      string     `json:"content_digest"`
	TextVersion        int        `json:"text_version"`
	ProposedAt         *time.Time `json:"proposed_at,omitempty"`
	RosterAsOf         *string    `json:"roster_as_of,omitempty"`
	RosterVerification string     `json:"roster_verification,omitempty"`
	RosterSnapshotID   *string    `json:"roster_snapshot_id,omitempty"`
	QuorumMetAt        *time.Time `json:"quorum_met_at,omitempty"`
	// Q10: set when voting was opened under a voting policy and an entitlement snapshot.
	VotingPolicyID        *string    `json:"voting_policy_id,omitempty"`
	EntitlementSnapshotID *string    `json:"entitlement_snapshot_id,omitempty"`
	VotingRound           int        `json:"voting_round"`
	VotingOpenedBy        *string    `json:"voting_opened_by,omitempty"`
	OpenedContentDigest   *string    `json:"opened_content_digest,omitempty"`
	OpenedPolicyHash      *string    `json:"opened_policy_hash,omitempty"`
	OpenedEntitlementHash *string    `json:"opened_entitlement_hash,omitempty"`
	MinutesVaultID        *string    `json:"minutes_vault_id,omitempty"`
	MinutesDigest         *string    `json:"minutes_digest,omitempty"`
	MinutesApprovedBy     *string    `json:"minutes_approved_by,omitempty"`
	MinutesApprovedAt     *time.Time `json:"minutes_approved_at,omitempty"`
	ExecutedBy            *string    `json:"executed_by,omitempty"`
	ExecutedAt            *time.Time `json:"executed_at,omitempty"`
	ExecutionVaultID      *string    `json:"execution_vault_id,omitempty"`
	ExecutionReference    *string    `json:"execution_reference,omitempty"`
	ArchivedBy            *string    `json:"archived_by,omitempty"`
	ArchivedAt            *time.Time `json:"archived_at,omitempty"`
	ArchiveReason         *string    `json:"archive_reason,omitempty"`
	// EffectiveState is derived on read, never stored.
	EffectiveState string `json:"effective_state"`
}

// DeriveEffectiveState is the "Effective" step of the lifecycle: an executed resolution is in force from its
// effective_from date until its effective_to date. Date-derived, so it is read from the clock, not stored.
func DeriveEffectiveState(status ResolutionStatus, effectiveFrom string, effectiveTo *string, now time.Time) string {
	if status != ResolutionStatusExecuted {
		return EffectiveNotYetExec
	}
	today := now.UTC().Format("2006-01-02")
	if effectiveFrom > today {
		return EffectivePending
	}
	if effectiveTo != nil && *effectiveTo != "" && *effectiveTo < today {
		return EffectiveExpired
	}
	return EffectiveEffective
}

// Requests.

type ProposeRequest struct {
	// ExpectedVersion is the optional optimistic-concurrency guard: the row_version the caller read.
	// The X-Expected-Version header is equivalent.
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

type AmendTextRequest struct {
	// ExpectedVersion is the optional optimistic-concurrency guard: the row_version the caller read.
	// The X-Expected-Version header is equivalent.
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	Content         string `json:"content"`
	Reason          string `json:"reason"`
}

type RecordConsentRequest struct {
	// Consent is GIVEN, DECLINED or ABSTAIN; it is stored in the same ledger as a vote (FOR, AGAINST, ABSTAIN).
	Consent string `json:"consent"`
	// EntitlementID and ProxyDelegationID: see CastVoteRequest.
	EntitlementID     string `json:"entitlement_id,omitempty"`
	ProxyDelegationID string `json:"proxy_delegation_id,omitempty"`
}

// ToVote maps a consent answer onto the ledger's vote values.
func (r RecordConsentRequest) ToVote() (Vote, bool) {
	switch strings.ToUpper(strings.TrimSpace(r.Consent)) {
	case "GIVEN":
		return VoteFor, true
	case "DECLINED":
		return VoteAgainst, true
	case "ABSTAIN":
		return VoteAbstain, true
	}
	return "", false
}

type DeclareConflictRequest struct {
	Nature string `json:"nature"`
}

type ApproveMinutesRequest struct {
	// ExpectedVersion is the optional optimistic-concurrency guard: the row_version the caller read.
	// The X-Expected-Version header is equivalent.
	ExpectedVersion        *int64 `json:"expected_version,omitempty"`
	MinutesDocumentVaultID string `json:"minutes_document_vault_id"`
	MinutesDigest          string `json:"minutes_digest,omitempty"`
}

type ExecuteResolutionRequest struct {
	// ExpectedVersion is the optional optimistic-concurrency guard: the row_version the caller read.
	// The X-Expected-Version header is equivalent.
	ExpectedVersion          *int64 `json:"expected_version,omitempty"`
	ExecutionDocumentVaultID string `json:"execution_document_vault_id"`
	ExecutionReference       string `json:"execution_reference,omitempty"`
}

type ArchiveRequest struct {
	// ExpectedVersion is the optional optimistic-concurrency guard: the row_version the caller read.
	// The X-Expected-Version header is equivalent.
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	Reason          string `json:"reason"`
}

// Records.

type TextVersion struct {
	Version          int       `json:"version"`
	Content          string    `json:"content"`
	ContentDigest    string    `json:"content_digest"`
	ChangedBy        string    `json:"changed_by"`
	ChangedAt        time.Time `json:"changed_at"`
	Reason           string    `json:"reason,omitempty"`
	VotesInvalidated int       `json:"votes_invalidated"`
}

type VoteInvalidation struct {
	VoterPrincipalID string    `json:"voter_principal_id"`
	Vote             Vote      `json:"vote"`
	CastAt           time.Time `json:"cast_at"`
	CastBy           string    `json:"cast_by"`
	TextVersion      int       `json:"text_version"`
	InvalidatedAt    time.Time `json:"invalidated_at"`
	InvalidatedBy    string    `json:"invalidated_by"`
	Reason           string    `json:"reason,omitempty"`
}

type ConflictDeclaration struct {
	ConflictID       string    `json:"conflict_id"`
	ResolutionID     string    `json:"resolution_id"`
	VoterPrincipalID string    `json:"voter_principal_id"`
	Nature           string    `json:"nature"`
	DeclaredAt       time.Time `json:"declared_at"`
	DeclaredBy       string    `json:"declared_by"`
}

// ResolutionEvidence is GetResolutionEvidence: everything LEG-04 section 6 lists under Evidence/retention, with the
// limits of what this service verified stated beside it.
type ResolutionEvidence struct {
	Resolution        *BoardResolution      `json:"resolution"`
	TextVersions      []TextVersion         `json:"text_versions"`
	VoterPopulation   []VoterRosterEntry    `json:"voter_population"`
	Votes             []CastVoteRecord      `json:"votes"`
	VoteInvalidations []VoteInvalidation    `json:"vote_invalidations"`
	Conflicts         []ConflictDeclaration `json:"conflicts"`
	Quorum            *QuorumEvidence       `json:"quorum"`
	// Verification states what was and was not checked.
	Verification EvidenceVerification `json:"verification"`
	// AuthorizationEvidenceOnly: a passed or executed resolution authorises a target action; it does not perform it.
	AuthorizationEvidenceOnly bool `json:"authorization_evidence_only"`
	// PolicyVoting is the Q10 evidence: policy, entitlement snapshot, ballot and rejection ledgers, proxies, conflicts,
	// certification and external adoption.
	PolicyVoting *PolicyVotingEvidence `json:"policy_voting,omitempty"`
}

type EvidenceVerification struct {
	VoterPopulation   string `json:"voter_population"`   // UNVERIFIED (asserted by the caller) or REGISTER_SOURCED
	ConflictRules     string `json:"conflict_rules"`     // NOT_EVALUATED: recusal rules are not held here
	MinutesDocument   string `json:"minutes_document"`   // NOT_CHECKED against the document vault
	ExecutionDocument string `json:"execution_document"` // NOT_CHECKED against the document vault
	TextDigest        string `json:"text_digest"`        // MATCHES or MISMATCH, computed from the stored text
}

// ErrTextUnchanged: an amendment that does not change the text.
var ErrTextUnchanged = errors.New("the new text is identical to the current text")
