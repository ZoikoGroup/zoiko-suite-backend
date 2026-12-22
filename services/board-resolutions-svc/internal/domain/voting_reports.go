package domain

import "encoding/json"

// Blocker is one reason voting cannot be opened. Drafting and roster preview are never blocked; opening is.
type Blocker struct {
	Code           string   `json:"code"`
	Detail         string   `json:"detail"`
	EntitlementIDs []string `json:"entitlement_ids,omitempty"`
}

// Err renders the blocker as the coded refusal open-voting answers with.
func (b Blocker) Err() *CodedError {
	msg := b.Detail
	if len(b.EntitlementIDs) > 0 {
		msg += " [entitlements: "
		for i, id := range b.EntitlementIDs {
			if i > 0 {
				msg += ", "
			}
			msg += id
		}
		msg += "]"
	}
	return &CodedError{Code: b.Code, Msg: msg}
}

// PreviewEntitlement is one entitlement with what this service can and cannot establish about who may cast it.
type PreviewEntitlement struct {
	Entitlement
	// Eligibility is ELIGIBLE, INELIGIBLE, or NOT_EVALUATED when no policy is attached to evaluate it against.
	Eligibility      string `json:"eligibility"`
	IneligibleReason string `json:"ineligible_reason,omitempty"`
	// BindingStatus: VERIFIED (a verified binding valid now for a party allowed to vote it), PROXY_VERIFIED, or why not:
	// NOT_BOUND, UNVERIFIED, EXPIRED, REVOKED, NOT_YET_VALID.
	BindingStatus     string   `json:"binding_status"`
	BoundPrincipalIDs []string `json:"bound_principal_ids"`
	ConflictDeclared  bool     `json:"conflict_declared"`
}

// SnapshotPreview is the roster preview. It is read-only and can be produced without an approved policy.
type SnapshotPreview struct {
	Preview              bool                 `json:"preview"`
	ResolutionID         string               `json:"resolution_id"`
	SnapshotID           string               `json:"snapshot_id"`
	PolicyID             string               `json:"policy_id,omitempty"`
	PolicyStatus         string               `json:"policy_status"` // APPROVED / DRAFT / RETIRED, or NOT_CONFIGURED
	RegisterBasis        string               `json:"register_basis"`
	// EntriesCrossChecked is MATCHED or DISCREPANT for a register-referenced snapshot (entries reconciled with the
	// register read), NOT_CHECKED otherwise. Vote weights are never compared (see ReconcileWithRegister).
	EntriesCrossChecked string `json:"entries_cross_checked"`
	EligibleEntitlements int                  `json:"eligible_entitlements"`
	QuorumPopulation     string               `json:"quorum_population,omitempty"`
	Entitlements         []PreviewEntitlement `json:"entitlements"`
	OpenReady            bool                 `json:"open_ready"`
	Blockers             []Blocker            `json:"blockers"`
}

// TallyReport is the live tally. It is authoritative only when Certified is true.
type TallyReport struct {
	ResolutionID  string `json:"resolution_id"`
	VotingRound   int    `json:"voting_round"`
	PolicyID      string `json:"policy_id"`
	SnapshotID    string `json:"snapshot_id"`
	Certified     bool   `json:"certified"`
	Authoritative bool   `json:"authoritative"`
	Tally         *Tally `json:"tally"`
	LedgerHash    string `json:"ledger_hash"`
	TallyHash     string `json:"tally_hash"`
	Rejections    int    `json:"rejected_ballots"`
}

type BallotLedger struct {
	Ballots    []Ballot          `json:"ballots"`
	Rejections []BallotRejection `json:"rejections"`
	Restarts   []VotingRestart   `json:"restarts"`
}

// PolicyVotingEvidence is the Q10 section of the evidence package.
type PolicyVotingEvidence struct {
	Policy           *VotingPolicy         `json:"policy,omitempty"`
	Snapshot         *EntitlementSnapshot  `json:"entitlement_snapshot,omitempty"`
	Ledger           BallotLedger          `json:"ballot_ledger"`
	Conflicts        []EntitlementConflict `json:"entitlement_conflicts"`
	Proxies          []ProxyDelegation     `json:"proxy_delegations"`
	Certification    *Certification        `json:"certification,omitempty"`
	ExternalAdoption *ExternalAdoption     `json:"external_adoption,omitempty"`
	// IdentityBinding states what was and was not checked about the people behind the ballots.
	IdentityBinding string `json:"identity_binding"`
}

// rawTally lets a stored tally be returned verbatim.
func rawTally(t *Tally) json.RawMessage {
	raw, _ := json.Marshal(t)
	return raw
}

// RawTally is the canonical JSON of the tally, the exact bytes that are hashed.
func RawTally(t *Tally) json.RawMessage { return rawTally(t) }
