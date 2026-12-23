package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// Q10: versioned voting policy, entitlement snapshot and verified identity binding.
//
// A voting policy is DATA supplied by the company secretary / counsel and approved by someone else. This service
// ships no default policy and encodes no jurisdiction's rules: every rule below must be stated explicitly in the
// policy (a missing rule makes the policy invalid), and a policy only ever means what its approved rules say.

// CodedError is a refusal with a stable machine code. The code, not the message, is the contract.
type CodedError struct {
	Code string
	Msg  string
}

func (e *CodedError) Error() string { return e.Msg }

// Is makes errors.Is match on the code, so a CodedError wrapped with detail still equals its sentinel.
func (e *CodedError) Is(target error) bool {
	t, ok := target.(*CodedError)
	return ok && t.Code == e.Code
}

// WithDetail returns the same code with extra detail in the message.
func (e *CodedError) WithDetail(detail string) *CodedError {
	return &CodedError{Code: e.Code, Msg: e.Msg + ": " + detail}
}

func codedErr(code, msg string) *CodedError { return &CodedError{Code: code, Msg: msg} }

// Machine codes. The HTTP status of each is fixed in the handler.
const (
	CodeVotingPolicyRequired        = "voting_policy_required"
	CodeVotingPolicyNotApproved     = "voting_policy_not_approved"
	CodeVotingPolicyNotApplicable   = "voting_policy_not_applicable"
	CodeVotingPolicyChanged         = "voting_policy_changed"
	CodeIdentityBindingUnverified   = "identity_binding_unverified"
	CodeEntitlementSnapshotRequired = "entitlement_snapshot_required"
	CodeStaleRegister               = "stale_register"
	CodeRegisterNotVerified         = "register_not_verified"
	// CodeRegisterSnapshotRequired: REQUIRE_REGISTER_REFERENCED_ENTITLEMENT is on and the entitlement snapshot is only
	// asserted by a caller, not tied to a successful read of the legal entity's register (directive L19).
	CodeRegisterSnapshotRequired = "register_snapshot_required"
	CodeEntitlementNotFound         = "entitlement_not_found"
	CodeEntitlementNotEligible      = "entitlement_not_eligible"
	CodeEntitlementRequired         = "entitlement_required"
	CodeDuplicateBallot             = "duplicate_ballot"
	CodeProxyNotAuthorized          = "proxy_not_authorized"
	CodeProxiesNotPermitted         = "proxies_not_permitted"
	CodeConflictedVoterBlocked      = "conflicted_voter_blocked"
	CodeProposalTextChanged         = "proposal_text_changed"
	CodeControlledRestartRequired   = "controlled_restart_required"
	CodeVotingNotOpen               = "voting_not_open"
	CodePolicyInvalid               = "voting_policy_invalid"
	CodeInvalidEntitlement          = "invalid_entitlement"
	CodeEvidenceRequired            = "evidence_required"
	CodeNotIndependent              = "independent_principal_required"
	CodeInvalidState                = "invalid_state"
	CodeNotFound                    = "not_found"
	CodeExternalAdoptionState       = "external_adoption_state"
	CodeEntitlementSnapshotChanged  = "entitlement_snapshot_changed"
)

var (
	ErrVotingPolicyRequired        = codedErr(CodeVotingPolicyRequired, "an approved voting policy is required to open or certify voting; this resolution has none")
	ErrVotingPolicyNotApproved     = codedErr(CodeVotingPolicyNotApproved, "the voting policy is not APPROVED")
	ErrVotingPolicyNotApplicable   = codedErr(CodeVotingPolicyNotApplicable, "the voting policy does not apply to this resolution")
	ErrVotingPolicyChanged         = codedErr(CodeVotingPolicyChanged, "the voting policy no longer matches the one voting opened under")
	ErrIdentityBindingUnverified   = codedErr(CodeIdentityBindingUnverified, "identity binding is missing, unverified, expired or revoked")
	ErrEntitlementSnapshotRequired = codedErr(CodeEntitlementSnapshotRequired, "an entitlement snapshot of this resolution is required to open voting")
	ErrStaleRegister               = codedErr(CodeStaleRegister, "the source register snapshot is stale")
	ErrRegisterNotVerified         = codedErr(CodeRegisterNotVerified, "the policy requires a register-sourced entitlement snapshot")
	ErrRegisterSnapshotRequired    = codedErr(CodeRegisterSnapshotRequired, "this deployment requires an entitlement snapshot that references a successful read of the legal entity's register; an asserted snapshot cannot open voting")
	ErrEntitlementNotFound         = codedErr(CodeEntitlementNotFound, "entitlement is not in the frozen entitlement snapshot of this resolution")
	ErrEntitlementNotEligible      = codedErr(CodeEntitlementNotEligible, "entitlement is not eligible to vote")
	ErrEntitlementRequired         = codedErr(CodeEntitlementRequired, "entitlement_id is required: this resolution is decided by entitlement, not by user")
	ErrDuplicateBallot             = codedErr(CodeDuplicateBallot, "an accepted ballot already exists for this entitlement in this voting round")
	ErrProxyNotAuthorized          = codedErr(CodeProxyNotAuthorized, "the caller is not authorized to cast this entitlement")
	ErrProxiesNotPermitted         = codedErr(CodeProxiesNotPermitted, "the voting policy does not permit proxies")
	ErrConflictedVoterBlocked      = codedErr(CodeConflictedVoterBlocked, "the voting policy blocks a conflicted voter from casting")
	ErrProposalTextChanged         = codedErr(CodeProposalTextChanged, "the proposal text changed after voting opened; a controlled restart is required")
	ErrControlledRestartRequired   = codedErr(CodeControlledRestartRequired, "voting is open under a frozen policy and population; restart voting before changing the proposal")
	ErrVotingNotOpen               = codedErr(CodeVotingNotOpen, "voting is not open for this resolution")
	ErrInvalidEntitlement          = codedErr(CodeInvalidEntitlement, "invalid entitlement")
	ErrNotIndependent              = codedErr(CodeNotIndependent, "a different principal is required")
	ErrInvalidState                = codedErr(CodeInvalidState, "the record is not in a state that allows this command")
	ErrNotFound                    = codedErr(CodeNotFound, "record not found")
	ErrEntitlementSnapshotChanged  = codedErr(CodeEntitlementSnapshotChanged, "the entitlement snapshot no longer matches the population frozen when voting opened")
	ErrExternalAdoptionState       = codedErr(CodeExternalAdoptionState, "the external adoption record is not in a state that allows this command")
)

// ---------------------------------------------------------------- policy rules

const (
	DecisionBoard             = "BOARD"
	DecisionCommittee         = "COMMITTEE"
	DecisionShareholderClass  = "SHAREHOLDER_CLASS"
	DecisionGeneralMeeting    = "GENERAL_MEETING"
	DecisionWrittenResolution = "WRITTEN_RESOLUTION"

	PolicyStatusDraft    = "DRAFT"
	PolicyStatusApproved = "APPROVED"
	PolicyStatusRetired  = "RETIRED"

	VotingMethodPoll           = "POLL"
	VotingMethodShowOfHands    = "SHOW_OF_HANDS"
	VotingMethodWrittenConsent = "WRITTEN_CONSENT"

	WeightEntitlement       = "ENTITLEMENT_WEIGHT"
	WeightOnePerEntitlement = "ONE_PER_ENTITLEMENT"

	ConflictCount            = "COUNT"
	ConflictExcludeFromTally = "EXCLUDE_FROM_TALLY"
	ConflictExcludeFromAll   = "EXCLUDE_FROM_QUORUM_AND_TALLY"
	ConflictBlockVote        = "BLOCK_VOTE"

	JointAnyOne     = "ANY_ONE"
	JointFirstNamed = "FIRST_NAMED_ONLY"

	BasisExcludingAbstentions = "VOTES_CAST_EXCLUDING_ABSTENTIONS"
	BasisIncludingAbstentions = "VOTES_CAST_INCLUDING_ABSTENTIONS"
	BasisEligiblePopulation   = "ELIGIBLE_POPULATION"

	CompareGreaterThan = "GREATER_THAN"
	CompareAtLeast     = "AT_LEAST"

	RoundExact = "EXACT"
	RoundUp    = "UP_TO_WHOLE_UNIT"
	RoundDown  = "DOWN_TO_WHOLE_UNIT"

	TieFail        = "FAIL"
	TieCastingVote = "CASTING_VOTE"

	CapacitySeat    = "SEAT"
	CapacityHolding = "HOLDING"

	RightsVoting    = "VOTING"
	RightsNonVoting = "NON_VOTING"
)

// QuorumRule: the quorum population is the eligible weight (after exclusions); the numerator is the weight present.
type QuorumRule struct {
	Required    *bool `json:"required"`
	Numerator   int64 `json:"numerator"`
	Denominator int64 `json:"denominator"`
	// MinimumPresentEntitlements is an additional head-count floor (0 = none).
	MinimumPresentEntitlements int `json:"minimum_present_entitlements"`
}

// ThresholdRule: the resolution passes when FOR compares to (numerator/denominator x basis) as stated.
type ThresholdRule struct {
	Numerator        int64  `json:"numerator"`
	Denominator      int64  `json:"denominator"`
	Comparison       string `json:"comparison"`
	DenominatorBasis string `json:"denominator_basis"`
	Rounding         string `json:"rounding"`
}

type TieRule struct {
	Mode string `json:"mode"`
	// CastingVoteSeatID names the seat whose own ballot decides a tie (CASTING_VOTE only).
	CastingVoteSeatID string `json:"casting_vote_seat_id,omitempty"`
}

// PolicyRules is the content of a voting policy. Every field is required; nothing is defaulted.
type PolicyRules struct {
	VotingMethod                 string        `json:"voting_method"`
	WeightBasis                  string        `json:"weight_basis"`
	PermittedCapacities          []string      `json:"permitted_capacities"`
	EligibleShareClassIDs        []string      `json:"eligible_share_class_ids,omitempty"`
	Quorum                       QuorumRule    `json:"quorum"`
	AbstentionsCountTowardQuorum *bool         `json:"abstentions_count_toward_quorum"`
	Threshold                    ThresholdRule `json:"threshold"`
	ConflictedVoters             string        `json:"conflicted_voters"`
	ProxiesAllowed               *bool         `json:"proxies_allowed"`
	JointHolderRule              string        `json:"joint_holder_rule"`
	RequireRegisterSourced       *bool         `json:"require_register_sourced"`
	Tie                          TieRule       `json:"tie"`
}

func oneOf(v string, set ...string) bool {
	for _, s := range set {
		if v == s {
			return true
		}
	}
	return false
}

// Validate refuses an incomplete or self-contradictory rule set. It never fills a gap.
func (r *PolicyRules) Validate() error {
	var missing []string
	need := func(ok bool, what string) {
		if !ok {
			missing = append(missing, what)
		}
	}
	need(oneOf(r.VotingMethod, VotingMethodPoll, VotingMethodShowOfHands, VotingMethodWrittenConsent),
		"voting_method (POLL|SHOW_OF_HANDS|WRITTEN_CONSENT)")
	need(oneOf(r.WeightBasis, WeightEntitlement, WeightOnePerEntitlement), "weight_basis (ENTITLEMENT_WEIGHT|ONE_PER_ENTITLEMENT)")
	need(len(r.PermittedCapacities) > 0, "permitted_capacities")
	for _, c := range r.PermittedCapacities {
		need(oneOf(c, CapacitySeat, CapacityHolding), "permitted_capacities values (SEAT|HOLDING)")
	}
	need(r.Quorum.Required != nil, "quorum.required")
	if r.Quorum.Required != nil && *r.Quorum.Required {
		need(r.Quorum.Denominator > 0 && r.Quorum.Numerator > 0 && r.Quorum.Numerator <= r.Quorum.Denominator,
			"quorum.numerator/denominator (0 < n <= d)")
	}
	need(r.Quorum.MinimumPresentEntitlements >= 0, "quorum.minimum_present_entitlements (>= 0)")
	need(r.AbstentionsCountTowardQuorum != nil, "abstentions_count_toward_quorum")
	need(r.Threshold.Denominator > 0 && r.Threshold.Numerator > 0 && r.Threshold.Numerator <= r.Threshold.Denominator,
		"threshold.numerator/denominator (0 < n <= d)")
	need(oneOf(r.Threshold.Comparison, CompareGreaterThan, CompareAtLeast), "threshold.comparison (GREATER_THAN|AT_LEAST)")
	need(oneOf(r.Threshold.DenominatorBasis, BasisExcludingAbstentions, BasisIncludingAbstentions, BasisEligiblePopulation),
		"threshold.denominator_basis")
	need(oneOf(r.Threshold.Rounding, RoundExact, RoundUp, RoundDown), "threshold.rounding (EXACT|UP_TO_WHOLE_UNIT|DOWN_TO_WHOLE_UNIT)")
	need(oneOf(r.ConflictedVoters, ConflictCount, ConflictExcludeFromTally, ConflictExcludeFromAll, ConflictBlockVote), "conflicted_voters")
	need(r.ProxiesAllowed != nil, "proxies_allowed")
	need(oneOf(r.JointHolderRule, JointAnyOne, JointFirstNamed), "joint_holder_rule (ANY_ONE|FIRST_NAMED_ONLY)")
	need(r.RequireRegisterSourced != nil, "require_register_sourced")
	need(oneOf(r.Tie.Mode, TieFail, TieCastingVote), "tie.mode (FAIL|CASTING_VOTE)")
	if r.Tie.Mode == TieCastingVote {
		need(strings.TrimSpace(r.Tie.CastingVoteSeatID) != "", "tie.casting_vote_seat_id")
	} else {
		need(r.Tie.CastingVoteSeatID == "", "tie.casting_vote_seat_id must be empty unless mode is CASTING_VOTE")
	}
	if len(missing) > 0 {
		return codedErr(CodePolicyInvalid, "the voting policy rules are incomplete or invalid: "+strings.Join(missing, "; "))
	}
	return nil
}

func (r *PolicyRules) capacityPermitted(c string) bool { return oneOf(c, r.PermittedCapacities...) }

// DecodeRules parses a rules document strictly (unknown members are refused).
func DecodeRules(raw []byte) (*PolicyRules, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var r PolicyRules
	if err := dec.Decode(&r); err != nil {
		return nil, codedErr(CodePolicyInvalid, "the voting policy rules are not valid: "+err.Error())
	}
	return &r, nil
}

// VotingPolicy is one version of a policy for an entity and decision type.
type VotingPolicy struct {
	PolicyID            string      `json:"policy_id"`
	TenantID            string      `json:"tenant_id,omitempty"`
	LegalEntityID       string      `json:"legal_entity_id"`
	PolicyKey           string      `json:"policy_key"`
	Version             int         `json:"version"`
	DecisionType        string      `json:"decision_type"`
	Jurisdiction        string      `json:"jurisdiction"`
	InstrumentRef       string      `json:"instrument_ref"`
	InstrumentVersion   string      `json:"instrument_version"`
	EffectiveFrom       string      `json:"effective_from"`
	EffectiveTo         *string     `json:"effective_to,omitempty"`
	Rules               PolicyRules `json:"rules"`
	ContentHash         string      `json:"content_hash"`
	Status              string      `json:"status"`
	AuthoredBy          string      `json:"authored_by"`
	AuthoredAt          time.Time   `json:"authored_at"`
	ApprovedBy          *string     `json:"approved_by,omitempty"`
	ApprovalEvidenceRef *string     `json:"approval_evidence_ref,omitempty"`
	ApprovedAt          *time.Time  `json:"approved_at,omitempty"`
	RetiredBy           *string     `json:"retired_by,omitempty"`
	RetiredAt           *time.Time  `json:"retired_at,omitempty"`
	RetirementReason    *string     `json:"retirement_reason,omitempty"`
	RowVersion          int64       `json:"row_version"`
}

// ComputeContentHash is the sha256 of the policy's canonical content (everything that is immutable once written).
func (p *VotingPolicy) ComputeContentHash() string {
	to := ""
	if p.EffectiveTo != nil {
		to = *p.EffectiveTo
	}
	rules, _ := json.Marshal(p.Rules)
	sum := sha256.Sum256([]byte(strings.Join([]string{
		p.LegalEntityID, p.PolicyKey, fmt.Sprint(p.Version), p.DecisionType, p.Jurisdiction, p.InstrumentRef,
		p.InstrumentVersion, p.EffectiveFrom, to, string(rules),
	}, "\x1f")))
	return hex.EncodeToString(sum[:])
}

// EffectiveOn reports whether the policy's window covers the date (YYYY-MM-DD).
func (p *VotingPolicy) EffectiveOn(date string) bool {
	if date < p.EffectiveFrom {
		return false
	}
	return p.EffectiveTo == nil || *p.EffectiveTo == "" || date <= *p.EffectiveTo
}

// DecisionTypeFor says which decision types a resolution mode may use. A written-consent resolution uses a
// WRITTEN_RESOLUTION policy; a meeting resolution any other. No jurisdictional meaning is attached.
func DecisionTypeAllowedForMode(decisionType, mode string) bool {
	if mode == ModeWrittenConsent {
		return decisionType == DecisionWrittenResolution
	}
	return decisionType != DecisionWrittenResolution
}

type CreateVotingPolicyRequest struct {
	PolicyKey         string      `json:"policy_key"`
	LegalEntityID     string      `json:"legal_entity_id"`
	DecisionType      string      `json:"decision_type"`
	Jurisdiction      string      `json:"jurisdiction"`
	InstrumentRef     string      `json:"instrument_ref"`
	InstrumentVersion string      `json:"instrument_version"`
	EffectiveFrom     string      `json:"effective_from"`
	EffectiveTo       *string     `json:"effective_to,omitempty"`
	Rules             PolicyRules `json:"rules"`
	// AuthoredBy, when sent, must be the authenticated principal.
	AuthoredBy string `json:"authored_by,omitempty"`
}

type ApproveVotingPolicyRequest struct {
	ExpectedVersion     *int64 `json:"expected_version,omitempty"`
	ApprovalEvidenceRef string `json:"approval_evidence_ref"`
}

type RetireVotingPolicyRequest struct {
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	Reason          string `json:"reason"`
}

type VotingPolicyFilter struct {
	LegalEntityID string
	Status        string
	DecisionType  string
	PolicyKey     string
	Limit, Offset int
}

// Validate checks a create request; it does not default anything.
func (r *CreateVotingPolicyRequest) Validate() error {
	for name, v := range map[string]string{
		"policy_key": r.PolicyKey, "legal_entity_id": r.LegalEntityID, "jurisdiction": r.Jurisdiction,
		"instrument_ref": r.InstrumentRef, "instrument_version": r.InstrumentVersion,
	} {
		if strings.TrimSpace(v) == "" {
			return codedErr(CodePolicyInvalid, name+" is required")
		}
	}
	if !oneOf(r.DecisionType, DecisionBoard, DecisionCommittee, DecisionShareholderClass, DecisionGeneralMeeting, DecisionWrittenResolution) {
		return codedErr(CodePolicyInvalid, "decision_type must be BOARD, COMMITTEE, SHAREHOLDER_CLASS, GENERAL_MEETING or WRITTEN_RESOLUTION")
	}
	if _, err := time.Parse("2006-01-02", r.EffectiveFrom); err != nil {
		return codedErr(CodePolicyInvalid, "effective_from must be YYYY-MM-DD")
	}
	if r.EffectiveTo != nil {
		if _, err := time.Parse("2006-01-02", *r.EffectiveTo); err != nil {
			return codedErr(CodePolicyInvalid, "effective_to must be YYYY-MM-DD")
		}
		if *r.EffectiveTo < r.EffectiveFrom {
			return codedErr(CodePolicyInvalid, "effective_to is before effective_from")
		}
	}
	return r.Rules.Validate()
}

// ---------------------------------------------------------------- identity bindings

const (
	BindingPrincipal      = "PRINCIPAL"
	BindingRepresentative = "REPRESENTATIVE"

	BindingUnverified = "UNVERIFIED"
	BindingVerified   = "VERIFIED"
)

// IdentityBinding maps a canonical ORG party to a verified human IAM principal (or an authorized representative).
// The register's person id is never assumed to be a principal id: this record is the only link.
type IdentityBinding struct {
	BindingID               string     `json:"binding_id"`
	TenantID                string     `json:"tenant_id,omitempty"`
	LegalEntityID           string     `json:"legal_entity_id"`
	PartyID                 string     `json:"party_id"`
	PrincipalID             string     `json:"principal_id"`
	BindingKind             string     `json:"binding_kind"`
	AuthorityEvidenceRef    *string    `json:"authority_evidence_ref,omitempty"`
	ValidFrom               time.Time  `json:"valid_from"`
	ValidTo                 *time.Time `json:"valid_to,omitempty"`
	Provenance              string     `json:"provenance"`
	RecordedBy              string     `json:"recorded_by"`
	RecordedAt              time.Time  `json:"recorded_at"`
	VerificationStatus      string     `json:"verification_status"`
	VerifiedBy              *string    `json:"verified_by,omitempty"`
	VerifiedAt              *time.Time `json:"verified_at,omitempty"`
	VerificationEvidenceRef *string    `json:"verification_evidence_ref,omitempty"`
	RevokedBy               *string    `json:"revoked_by,omitempty"`
	RevokedAt               *time.Time `json:"revoked_at,omitempty"`
	RevocationEffectiveAt   *time.Time `json:"revocation_effective_at,omitempty"`
	RevocationReason        *string    `json:"revocation_reason,omitempty"`
	RowVersion              int64      `json:"row_version"`
	// IAMPrincipalCheck is NOT_CHECKED: this service has no IAM lookup; verification is the independent
	// attestation recorded here, not a live IAM query.
	IAMPrincipalCheck string `json:"iam_principal_check"`
}

// ValidAt reports whether the binding authorises its principal at instant t, and if not why.
func (b *IdentityBinding) ValidAt(t time.Time) (bool, string) {
	switch {
	case b.VerificationStatus != BindingVerified:
		return false, "unverified"
	case t.Before(b.ValidFrom):
		return false, "not_yet_valid"
	case b.ValidTo != nil && !t.Before(*b.ValidTo):
		return false, "expired"
	case b.RevocationEffectiveAt != nil && !t.Before(*b.RevocationEffectiveAt):
		return false, "revoked"
	}
	return true, ""
}

type RecordIdentityBindingRequest struct {
	LegalEntityID        string     `json:"legal_entity_id"`
	PartyID              string     `json:"party_id"`
	PrincipalID          string     `json:"principal_id"`
	BindingKind          string     `json:"binding_kind"`
	AuthorityEvidenceRef string     `json:"authority_evidence_ref,omitempty"`
	ValidFrom            time.Time  `json:"valid_from"`
	ValidTo              *time.Time `json:"valid_to,omitempty"`
	Provenance           string     `json:"provenance"`
}

func (r *RecordIdentityBindingRequest) Validate() error {
	for name, v := range map[string]string{
		"legal_entity_id": r.LegalEntityID, "party_id": r.PartyID, "principal_id": r.PrincipalID, "provenance": r.Provenance,
	} {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%w: %s is required", ErrInvalidField, name)
		}
	}
	if !oneOf(r.BindingKind, BindingPrincipal, BindingRepresentative) {
		return fmt.Errorf("%w: binding_kind must be PRINCIPAL or REPRESENTATIVE", ErrInvalidField)
	}
	if r.BindingKind == BindingRepresentative && strings.TrimSpace(r.AuthorityEvidenceRef) == "" {
		return fmt.Errorf("%w: authority_evidence_ref is required for a REPRESENTATIVE binding", ErrInvalidField)
	}
	if r.ValidFrom.IsZero() {
		return fmt.Errorf("%w: valid_from is required", ErrInvalidField)
	}
	if r.ValidTo != nil && !r.ValidTo.After(r.ValidFrom) {
		return fmt.Errorf("%w: valid_to must be after valid_from", ErrInvalidField)
	}
	return nil
}

type VerifyIdentityBindingRequest struct {
	ExpectedVersion         *int64 `json:"expected_version,omitempty"`
	VerificationEvidenceRef string `json:"verification_evidence_ref"`
}

type RevokeIdentityBindingRequest struct {
	ExpectedVersion *int64     `json:"expected_version,omitempty"`
	Reason          string     `json:"reason"`
	EffectiveAt     *time.Time `json:"effective_at,omitempty"`
}

type IdentityBindingFilter struct {
	LegalEntityID, PartyID, PrincipalID string
	Limit, Offset                       int
}

// ---------------------------------------------------------------- entitlement snapshots

// Weight is an exact rational. Numbers are decimal strings so any size is exact; there is no float anywhere.
type Weight struct {
	Numerator   string `json:"numerator"`
	Denominator string `json:"denominator"`
}

// Rat parses the weight: numerator >= 0, denominator >= 1 (default 1 when empty).
func (w Weight) Rat() (*big.Rat, error) {
	n, ok := new(big.Int).SetString(strings.TrimSpace(w.Numerator), 10)
	if !ok || n.Sign() < 0 {
		return nil, ErrInvalidEntitlement.WithDetail("weight.numerator must be a non-negative integer string")
	}
	d := big.NewInt(1)
	if strings.TrimSpace(w.Denominator) != "" {
		var ok2 bool
		d, ok2 = new(big.Int).SetString(strings.TrimSpace(w.Denominator), 10)
		if !ok2 || d.Sign() <= 0 {
			return nil, ErrInvalidEntitlement.WithDetail("weight.denominator must be a positive integer string")
		}
	}
	if len(n.String()) > 39 || len(d.String()) > 39 {
		return nil, ErrInvalidEntitlement.WithDetail("weight exceeds 39 digits")
	}
	return new(big.Rat).SetFrac(n, d), nil
}

type Restriction struct {
	Code        string `json:"code"`
	Description string `json:"description,omitempty"`
	// BlocksVoting: the restriction stops this entitlement voting on this resolution.
	BlocksVoting bool `json:"blocks_voting"`
}

// EntitlementInput is one eligible seat or holding as supplied (from the register) for the snapshot.
type EntitlementInput struct {
	PartyID         string        `json:"party_id"`
	JointPartyIDs   []string      `json:"joint_party_ids,omitempty"`
	CapacityKind    string        `json:"capacity_kind"`
	SeatID          string        `json:"seat_id,omitempty"`
	HoldingID       string        `json:"holding_id,omitempty"`
	ShareClassID    string        `json:"share_class_id,omitempty"`
	VotingRights    string        `json:"voting_rights"`
	Weight          Weight        `json:"weight"`
	Restrictions    []Restriction `json:"restrictions,omitempty"`
	Excluded        bool          `json:"excluded,omitempty"`
	ExclusionReason string        `json:"exclusion_reason,omitempty"`
}

// Validate checks the shape. The capacity ids are separate: a seat has a seat_id only; a holding has a holding_id
// and a share_class_id only.
func (e *EntitlementInput) Validate() error {
	if strings.TrimSpace(e.PartyID) == "" {
		return ErrInvalidEntitlement.WithDetail("party_id is required")
	}
	switch e.CapacityKind {
	case CapacitySeat:
		if strings.TrimSpace(e.SeatID) == "" || e.HoldingID != "" || e.ShareClassID != "" {
			return ErrInvalidEntitlement.WithDetail("a SEAT entitlement needs seat_id and no holding_id/share_class_id")
		}
	case CapacityHolding:
		if strings.TrimSpace(e.HoldingID) == "" || strings.TrimSpace(e.ShareClassID) == "" || e.SeatID != "" {
			return ErrInvalidEntitlement.WithDetail("a HOLDING entitlement needs holding_id and share_class_id and no seat_id")
		}
	default:
		return ErrInvalidEntitlement.WithDetail("capacity_kind must be SEAT or HOLDING")
	}
	if !oneOf(e.VotingRights, RightsVoting, RightsNonVoting) {
		return ErrInvalidEntitlement.WithDetail("voting_rights must be VOTING or NON_VOTING")
	}
	if _, err := e.Weight.Rat(); err != nil {
		return err
	}
	if e.Excluded && strings.TrimSpace(e.ExclusionReason) == "" {
		return ErrInvalidEntitlement.WithDetail("exclusion_reason is required for an excluded entitlement")
	}
	for _, rs := range e.Restrictions {
		if strings.TrimSpace(rs.Code) == "" {
			return ErrInvalidEntitlement.WithDetail("a restriction needs a code")
		}
	}
	return nil
}

type Entitlement struct {
	EntitlementID string `json:"entitlement_id"`
	EntitlementInput
}

type EntitlementSnapshot struct {
	SnapshotID            string        `json:"snapshot_id"`
	TenantID              string        `json:"tenant_id,omitempty"`
	ResolutionID          string        `json:"resolution_id"`
	LegalEntityID         string        `json:"legal_entity_id"`
	PolicyID              *string       `json:"policy_id,omitempty"`
	RecordDate            string        `json:"record_date"`
	SourceRegisterVersion string        `json:"source_register_version"`
	SourceRegisterRef     string        `json:"source_register_ref,omitempty"`
	RosterSnapshotID      *string       `json:"roster_snapshot_id,omitempty"`
	RegisterBasis         string        `json:"register_basis"`
	EntitlementHash       string        `json:"entitlement_hash"`
	CreatedBy             string        `json:"created_by"`
	CreatedAt             time.Time     `json:"created_at"`
	Entitlements          []Entitlement `json:"entitlements"`
	// EntriesCrossChecked is NOT_CHECKED when the snapshot is read on its own; open-readiness and certification
	// reconcile a register-referenced snapshot with the register read it names and report MATCHED or DISCREPANT.
	EntriesCrossChecked string `json:"entries_cross_checked"`
}

const (
	RegisterBasisReferenced = "REGISTER_REFERENCED"
	RegisterBasisAsserted   = "ASSERTED"
)

type CreateEntitlementSnapshotRequest struct {
	PolicyID              string             `json:"policy_id,omitempty"`
	RecordDate            string             `json:"record_date"`
	SourceRegisterVersion string             `json:"source_register_version"`
	SourceRegisterRef     string             `json:"source_register_ref,omitempty"`
	RosterSnapshotID      string             `json:"roster_snapshot_id,omitempty"`
	Entitlements          []EntitlementInput `json:"entitlements"`
}

func (r *CreateEntitlementSnapshotRequest) Validate() error {
	if _, err := time.Parse("2006-01-02", r.RecordDate); err != nil {
		return fmt.Errorf("%w: record_date must be YYYY-MM-DD", ErrInvalidField)
	}
	if strings.TrimSpace(r.SourceRegisterVersion) == "" {
		return fmt.Errorf("%w: source_register_version is required", ErrInvalidField)
	}
	if len(r.Entitlements) == 0 {
		return ErrInvalidEntitlement.WithDetail("an entitlement snapshot needs at least one entitlement")
	}
	for i := range r.Entitlements {
		if err := r.Entitlements[i].Validate(); err != nil {
			return err
		}
	}
	return nil
}

// HashEntitlements is the sha256 of the entitlements in canonical order (entitlement ids excluded: they are minted
// per snapshot), so the same population hashes the same.
func HashEntitlements(ents []Entitlement) string {
	lines := make([]string, 0, len(ents))
	for _, e := range ents {
		rat, err := e.Weight.Rat()
		w := "invalid"
		if err == nil {
			w = rat.String()
		}
		joint := append([]string(nil), e.JointPartyIDs...)
		restrList := e.Restrictions
		if restrList == nil {
			restrList = []Restriction{}
		}
		restr, _ := json.Marshal(restrList)
		lines = append(lines, strings.Join([]string{
			e.PartyID, strings.Join(joint, ","), e.CapacityKind, e.SeatID, e.HoldingID, e.ShareClassID, e.VotingRights, w,
			fmt.Sprint(e.Excluded), e.ExclusionReason, string(restr),
		}, "|"))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// Eligibility says whether the entitlement may vote under the policy rules, and if not why. Share count alone does
// not decide it: rights, exclusion, restrictions, class and capacity all do.
func (e *Entitlement) Eligibility(rules *PolicyRules) (bool, string) {
	switch {
	case e.Excluded:
		return false, "excluded: " + e.ExclusionReason
	case e.VotingRights != RightsVoting:
		return false, "non_voting"
	case !rules.capacityPermitted(e.CapacityKind):
		return false, "capacity_not_permitted_by_policy"
	case e.CapacityKind == CapacityHolding && len(rules.EligibleShareClassIDs) > 0 && !oneOf(e.ShareClassID, rules.EligibleShareClassIDs...):
		return false, "share_class_not_permitted_by_policy"
	}
	for _, rs := range e.Restrictions {
		if rs.BlocksVoting {
			return false, "restricted: " + rs.Code
		}
	}
	return true, ""
}

// PartiesAllowedToVote are the parties whose bound principals may cast the entitlement directly, per the policy's
// joint-holder rule. A sole holder is the only party.
func (e *Entitlement) PartiesAllowedToVote(rules *PolicyRules) []string {
	all := append([]string{e.PartyID}, e.JointPartyIDs...)
	if rules.JointHolderRule == JointFirstNamed {
		return all[:1]
	}
	return all
}

// ---------------------------------------------------------------- proxies, conflicts, ballots

type ProxyDelegation struct {
	DelegationID          string     `json:"delegation_id"`
	ResolutionID          string     `json:"resolution_id"`
	EntitlementID         string     `json:"entitlement_id"`
	ProxyPartyID          string     `json:"proxy_party_id"`
	Instruction           *string    `json:"instruction,omitempty"`
	InstrumentEvidenceRef string     `json:"instrument_evidence_ref"`
	ValidFrom             time.Time  `json:"valid_from"`
	ValidTo               *time.Time `json:"valid_to,omitempty"`
	RecordedBy            string     `json:"recorded_by"`
	RecordedAt            time.Time  `json:"recorded_at"`
	VerifiedBy            *string    `json:"verified_by,omitempty"`
	VerifiedAt            *time.Time `json:"verified_at,omitempty"`
	// RevokedAt is when the delegation stopped being usable (Round 2 Q6(b)). Revocation is prospective: a ballot cast
	// before it is kept; one cast at or after it is refused.
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
	RevokedBy        *string    `json:"revoked_by,omitempty"`
	RevocationReason *string    `json:"revocation_reason,omitempty"`
}

func (p *ProxyDelegation) ValidAt(t time.Time) (bool, string) {
	switch {
	case p.VerifiedBy == nil:
		return false, "unverified"
	case p.RevokedAt != nil && !t.Before(*p.RevokedAt):
		return false, "revoked"
	case t.Before(p.ValidFrom):
		return false, "not_yet_valid"
	case p.ValidTo != nil && !t.Before(*p.ValidTo):
		return false, "expired"
	}
	return true, ""
}

// RevokeProxyDelegationRequest revokes a proxy delegation from now on. A reason is required; the evidence reference
// (notice of revocation, instrument) is recorded as given and not checked here.
type RevokeProxyDelegationRequest struct {
	Reason      string `json:"reason"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

func (r *RevokeProxyDelegationRequest) Validate() error {
	if strings.TrimSpace(r.Reason) == "" {
		return ErrReasonRequired
	}
	return nil
}

type RecordProxyDelegationRequest struct {
	EntitlementID         string     `json:"entitlement_id"`
	ProxyPartyID          string     `json:"proxy_party_id"`
	Instruction           string     `json:"instruction,omitempty"`
	InstrumentEvidenceRef string     `json:"instrument_evidence_ref"`
	ValidFrom             time.Time  `json:"valid_from"`
	ValidTo               *time.Time `json:"valid_to,omitempty"`
}

func (r *RecordProxyDelegationRequest) Validate() error {
	if strings.TrimSpace(r.EntitlementID) == "" || strings.TrimSpace(r.ProxyPartyID) == "" ||
		strings.TrimSpace(r.InstrumentEvidenceRef) == "" || r.ValidFrom.IsZero() {
		return fmt.Errorf("%w: entitlement_id, proxy_party_id, instrument_evidence_ref and valid_from are required", ErrInvalidField)
	}
	if r.Instruction != "" && !Vote(r.Instruction).IsValid() {
		return fmt.Errorf("%w: instruction must be FOR, AGAINST or ABSTAIN", ErrInvalidField)
	}
	if r.ValidTo != nil && !r.ValidTo.After(r.ValidFrom) {
		return fmt.Errorf("%w: valid_to must be after valid_from", ErrInvalidField)
	}
	return nil
}

type EntitlementConflict struct {
	ConflictID    string    `json:"conflict_id"`
	ResolutionID  string    `json:"resolution_id"`
	EntitlementID string    `json:"entitlement_id"`
	Nature        string    `json:"nature"`
	EvidenceRef   string    `json:"evidence_ref,omitempty"`
	SelfDeclared  bool      `json:"self_declared"`
	DeclaredBy    string    `json:"declared_by"`
	DeclaredAt    time.Time `json:"declared_at"`
}

type DeclareEntitlementConflictRequest struct {
	EntitlementID string `json:"entitlement_id"`
	Nature        string `json:"nature"`
	// EvidenceRef is required when someone other than the entitlement's own voter records the conflict.
	EvidenceRef string `json:"evidence_ref,omitempty"`
}

const (
	CapacityDirect         = "DIRECT"
	CapacityRepresentative = "REPRESENTATIVE"
	CapacityProxy          = "PROXY"
)

// Ballot is one accepted ballot: one per entitlement per voting round.
type Ballot struct {
	BallotID          string    `json:"ballot_id"`
	ResolutionID      string    `json:"resolution_id"`
	VotingRound       int       `json:"voting_round"`
	EntitlementID     string    `json:"entitlement_id"`
	Vote              Vote      `json:"vote"`
	CastBy            string    `json:"cast_by"`
	CastPartyID       string    `json:"cast_party_id"`
	BindingID         string    `json:"binding_id"`
	CapacityBasis     string    `json:"capacity_basis"`
	ProxyDelegationID *string   `json:"proxy_delegation_id,omitempty"`
	PolicyID          string    `json:"policy_id"`
	TextDigest        string    `json:"text_digest"`
	CastAt            time.Time `json:"cast_at"`
	// ConflictDeclared: a conflict is on record for this entitlement.
	ConflictDeclared bool `json:"conflict_declared"`
}

// BallotRejection is a late or invalid ballot attempt. It is preserved and never counted.
type BallotRejection struct {
	RejectionID   string    `json:"rejection_id"`
	ResolutionID  string    `json:"resolution_id"`
	VotingRound   int       `json:"voting_round"`
	EntitlementID *string   `json:"entitlement_id,omitempty"`
	Vote          *string   `json:"vote,omitempty"`
	AttemptedBy   string    `json:"attempted_by"`
	RejectionCode string    `json:"rejection_code"`
	Detail        string    `json:"detail,omitempty"`
	AttemptedAt   time.Time `json:"attempted_at"`
}

type CastBallotRequest struct {
	EntitlementID     string `json:"entitlement_id"`
	Vote              Vote   `json:"vote"`
	ProxyDelegationID string `json:"proxy_delegation_id,omitempty"`
}

// ---------------------------------------------------------------- opening, certification, restart

type RestartVotingRequest struct {
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	Reason          string `json:"reason"`
}

type VotingRestart struct {
	RestartID          string    `json:"restart_id"`
	ResolutionID       string    `json:"resolution_id"`
	FromRound          int       `json:"from_round"`
	Reason             string    `json:"reason"`
	RestartedBy        string    `json:"restarted_by"`
	RestartedAt        time.Time `json:"restarted_at"`
	BallotsInvalidated int       `json:"ballots_invalidated"`
	PriorPolicyID      string    `json:"prior_policy_id,omitempty"`
	PriorSnapshotID    string    `json:"prior_snapshot_id,omitempty"`
	PriorTextDigest    string    `json:"prior_text_digest,omitempty"`
}

type Certification struct {
	CertificationID string          `json:"certification_id"`
	ResolutionID    string          `json:"resolution_id"`
	VotingRound     int             `json:"voting_round"`
	Outcome         string          `json:"outcome"`
	PolicyID        string          `json:"policy_id"`
	PolicyHash      string          `json:"policy_hash"`
	SnapshotID      string          `json:"snapshot_id"`
	EntitlementHash string          `json:"entitlement_hash"`
	TextDigest      string          `json:"text_digest"`
	LedgerHash      string          `json:"ledger_hash"`
	Tally           json.RawMessage `json:"tally"`
	TallyHash       string          `json:"tally_hash"`
	OpenedBy        string          `json:"opened_by"`
	CertifiedBy     string          `json:"certified_by"`
	CertifiedAt     time.Time       `json:"certified_at"`
	// AuthorityEvidenceOnly: a certified outcome is authority evidence, never an executed downstream act.
	AuthorityEvidenceOnly bool `json:"authority_evidence_only"`
}

// ---------------------------------------------------------------- external (paper / minuted) adoption

const (
	ResolutionStatusAdoptedExternal = ResolutionStatus("ADOPTED_EXTERNAL")

	AdoptionMinuted = "MINUTED_MEETING"
	AdoptionPaper   = "PAPER_WRITTEN_RESOLUTION"
	AdoptionOther   = "OTHER_EXTERNAL"
)

type ExternalAdoption struct {
	ResolutionID            string     `json:"resolution_id"`
	AdoptionMethod          string     `json:"adoption_method"`
	AdoptedOn               string     `json:"adopted_on"`
	EvidenceVaultID         string     `json:"evidence_vault_id"`
	EvidenceDigest          string     `json:"evidence_digest,omitempty"`
	Statement               string     `json:"statement"`
	TextDigest              string     `json:"text_digest"`
	RecordedBy              string     `json:"recorded_by"`
	RecordedAt              time.Time  `json:"recorded_at"`
	VerifiedBy              *string    `json:"verified_by,omitempty"`
	VerifiedAt              *time.Time `json:"verified_at,omitempty"`
	VerificationEvidenceRef *string    `json:"verification_evidence_ref,omitempty"`
	// Status is PENDING_VERIFICATION until an independent principal verifies it, then VERIFIED. Either way the
	// decision was taken outside this service: no votes were simulated.
	Status string `json:"status"`
	// VoteLedger is always NOT_APPLICABLE: an externally adopted resolution has no digital ballots here.
	VoteLedger string `json:"vote_ledger"`
}

type RecordExternalAdoptionRequest struct {
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	AdoptionMethod  string `json:"adoption_method"`
	AdoptedOn       string `json:"adopted_on"`
	EvidenceVaultID string `json:"evidence_vault_id"`
	EvidenceDigest  string `json:"evidence_digest,omitempty"`
	Statement       string `json:"statement"`
}

func (r *RecordExternalAdoptionRequest) Validate() error {
	if !oneOf(r.AdoptionMethod, AdoptionMinuted, AdoptionPaper, AdoptionOther) {
		return fmt.Errorf("%w: adoption_method must be MINUTED_MEETING, PAPER_WRITTEN_RESOLUTION or OTHER_EXTERNAL", ErrInvalidField)
	}
	if d, err := time.Parse("2006-01-02", r.AdoptedOn); err != nil || d.After(time.Now().UTC()) {
		return fmt.Errorf("%w: adopted_on must be a past or present YYYY-MM-DD date", ErrInvalidField)
	}
	if strings.TrimSpace(r.EvidenceVaultID) == "" || strings.TrimSpace(r.Statement) == "" {
		return fmt.Errorf("%w: evidence_vault_id and statement are required", ErrInvalidField)
	}
	return nil
}

type VerifyExternalAdoptionRequest struct {
	ExpectedVersion         *int64 `json:"expected_version,omitempty"`
	VerificationEvidenceRef string `json:"verification_evidence_ref"`
}

var ErrExternalAdoptionExists = errors.New("an external adoption is already recorded for this resolution")
