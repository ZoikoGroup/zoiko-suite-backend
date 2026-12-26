package domain

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Round 2 directive Q7: authority sufficiency before verified execution.
//
// A SigningAuthorityProfile is versioned DATA supplied by Legal. This service ships no profile and no limit: where a
// profile applies, the amount, currency, capacity, joint-signature and board-resolution rules are evaluated and a
// shortfall stops execution; there is no implicit unlimited authority. What the platform cannot see (delegation chain,
// revocation at signing, aggregate exposure, FX) is reported as NOT_CHECKED, never as passed.

type AuthorityProfileStatus string

const (
	AuthorityProfileDraft    AuthorityProfileStatus = "DRAFT"
	AuthorityProfileApproved AuthorityProfileStatus = "APPROVED"
	AuthorityProfileRetired  AuthorityProfileStatus = "RETIRED"
)

// Evaluation outcomes.
const (
	AuthoritySufficient   = "SUFFICIENT"
	AuthorityInsufficient = "INSUFFICIENT"
	AuthorityBlockedInput = "BLOCKED_MISSING_INPUT"
	AuthorityNoProfile    = "NO_PROFILE"
	AuthorityNotEvaluated = "NOT_EVALUATED"
)

// Reason codes of an evaluation.
const (
	ReasonNoOwnSignatory       = "NO_OWN_ENTITY_SIGNATORY"
	ReasonCapacityNotAllowed   = "CAPACITY_NOT_ALLOWED"
	ReasonAuthorityExpiryUnset = "AUTHORITY_EXPIRY_NOT_STATED"
	ReasonAuthorityExpired     = "AUTHORITY_EXPIRED_AT_SIGNING"
	ReasonValueMissing         = "CONTRACT_VALUE_MISSING"
	ReasonCurrencyMissing      = "CONTRACT_CURRENCY_MISSING"
	ReasonCurrencyAmbiguous    = "CURRENCY_NOT_COVERED_BY_PROFILE"
	ReasonValueNotExact        = "VALUE_NOT_EXACT_IN_MINOR_UNITS"
	ReasonAboveLimit           = "VALUE_ABOVE_AUTHORISED_LIMIT"
	ReasonJointSignatureNeeded = "JOINT_SIGNATURE_MISSING"
	ReasonBoardResolution      = "BOARD_RESOLUTION_REQUIRED"
)

const (
	CodeAuthorityInsufficient    = "execution_authority_insufficient"
	CodeAuthorityInputMissing    = "execution_authority_input_missing"
	CodeAuthorityProfileRequired = "authority_profile_required"
	CodeAuthorityProfileInvalid  = "authority_profile_invalid"
	CodeAuthorityProfileNotFound = "authority_profile_not_found"
	CodeAuthorityNotDecidable    = "authority_profile_not_decidable"
	CodeAuthoritySelfApproval    = "authority_profile_self_approval"
)

var ErrAuthorityProfileNotFound = &ExecutionError{Code: CodeAuthorityProfileNotFound, Message: "signing authority profile not found", Status: 404}

// SigningAuthorityProfile says who may sign for a legal entity, for a contract type and currency, up to which value.
// Amounts are integers in the currency's minor unit; ExponentMinor is the number of decimal places of that unit.
type SigningAuthorityProfile struct {
	ProfileID      string       `json:"profile_id"`
	TenantID       string       `json:"tenant_id"`
	ProfileKey     string       `json:"profile_key"`
	ProfileVersion int          `json:"profile_version"`
	ContractType   ContractType `json:"contract_type"`
	LegalEntityID  string       `json:"legal_entity_id"`
	Currency       string       `json:"currency"`
	MinorExponent  int          `json:"minor_unit_exponent"`
	// AllowedCapacities are the capacities (e.g. a title stated by the evidence) that may sign.
	AllowedCapacities []string `json:"allowed_capacities"`
	// SingleSignerLimitMinor is the highest value one authorised signatory may bind the entity to. Explicit: 0 means
	// no value may be signed by one signatory.
	SingleSignerLimitMinor int64 `json:"single_signer_limit_minor"`
	// JointSignerLimitMinor (optional) is the highest value that may be signed jointly by JointMinSignatories.
	JointSignerLimitMinor *int64 `json:"joint_signer_limit_minor,omitempty"`
	JointMinSignatories   *int   `json:"joint_min_signatories,omitempty"`
	// BoardResolutionAboveMinor (optional): above this value a board resolution reference must be stated.
	BoardResolutionAboveMinor *int64                 `json:"board_resolution_required_above_minor,omitempty"`
	LegalSourceRef            string                 `json:"legal_source_ref"`
	EffectiveFrom             string                 `json:"effective_from"`
	EffectiveTo               *string                `json:"effective_to,omitempty"`
	Status                    AuthorityProfileStatus `json:"status"`
	AuthoredBy                string                 `json:"authored_by"`
	AuthoredAt                time.Time              `json:"authored_at"`
	ApprovedBy                *string                `json:"approved_by,omitempty"`
	ApprovedAt                *time.Time             `json:"approved_at,omitempty"`
	ApprovalNote              *string                `json:"approval_note,omitempty"`
	RetiredBy                 *string                `json:"retired_by,omitempty"`
	RetiredAt                 *time.Time             `json:"retired_at,omitempty"`
	RetirementReason          *string                `json:"retirement_reason,omitempty"`
	RowVersion                int64                  `json:"row_version"`
}

func (p *SigningAuthorityProfile) Covers(date string) bool {
	if date < p.EffectiveFrom {
		return false
	}
	return p.EffectiveTo == nil || date <= *p.EffectiveTo
}

type CreateSigningAuthorityProfileRequest struct {
	ProfileKey                string       `json:"profile_key"`
	ContractType              ContractType `json:"contract_type"`
	LegalEntityID             string       `json:"legal_entity_id"`
	Currency                  string       `json:"currency"`
	MinorExponent             *int         `json:"minor_unit_exponent"`
	AllowedCapacities         []string     `json:"allowed_capacities"`
	SingleSignerLimitMinor    *int64       `json:"single_signer_limit_minor"`
	JointSignerLimitMinor     *int64       `json:"joint_signer_limit_minor,omitempty"`
	JointMinSignatories       *int         `json:"joint_min_signatories,omitempty"`
	BoardResolutionAboveMinor *int64       `json:"board_resolution_required_above_minor,omitempty"`
	LegalSourceRef            string       `json:"legal_source_ref"`
	EffectiveFrom             string       `json:"effective_from"`
	EffectiveTo               *string      `json:"effective_to,omitempty"`
	AuthoredBy                string       `json:"authored_by,omitempty"`
}

var (
	profileKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{1,79}$`)
)

// Validate normalises the request in place. Limits have no default: each must be stated.
func (r *CreateSigningAuthorityProfileRequest) Validate() error {
	bad := func(m string) error { return execErr(422, CodeAuthorityProfileInvalid, m, nil) }
	r.ProfileKey = strings.TrimSpace(r.ProfileKey)
	if !profileKeyRe.MatchString(r.ProfileKey) {
		return bad("profile_key must be 2-80 characters of letters, digits and _ . : -")
	}
	if !validContractType(r.ContractType) {
		return bad("contract_type is not a known contract type")
	}
	r.LegalEntityID = strings.TrimSpace(r.LegalEntityID)
	if r.LegalEntityID == "" {
		return bad("legal_entity_id is required: a profile is the authority of one legal entity")
	}
	r.Currency = strings.ToUpper(strings.TrimSpace(r.Currency))
	if !currencyRe.MatchString(r.Currency) {
		return bad("currency must be an ISO 4217 code (three capital letters)")
	}
	if r.MinorExponent == nil || *r.MinorExponent < 0 || *r.MinorExponent > 4 {
		return bad("minor_unit_exponent (0-4) must be stated explicitly; it is never inferred from the currency")
	}
	caps := make([]string, 0, len(r.AllowedCapacities))
	seen := map[string]bool{}
	for _, c := range r.AllowedCapacities {
		c = strings.TrimSpace(c)
		if c == "" || seen[strings.ToLower(c)] {
			continue
		}
		seen[strings.ToLower(c)] = true
		caps = append(caps, c)
	}
	if len(caps) == 0 {
		return bad("allowed_capacities must name at least one capacity")
	}
	r.AllowedCapacities = caps
	if r.SingleSignerLimitMinor == nil || *r.SingleSignerLimitMinor < 0 {
		return bad("single_signer_limit_minor must be stated explicitly (0 or more): there is no implicit unlimited authority")
	}
	if (r.JointSignerLimitMinor == nil) != (r.JointMinSignatories == nil) {
		return bad("joint_signer_limit_minor and joint_min_signatories go together")
	}
	if r.JointSignerLimitMinor != nil {
		if *r.JointMinSignatories < 2 || *r.JointMinSignatories > 10 {
			return bad("joint_min_signatories must be 2-10")
		}
		if *r.JointSignerLimitMinor < *r.SingleSignerLimitMinor {
			return bad("joint_signer_limit_minor cannot be lower than single_signer_limit_minor")
		}
	}
	if r.BoardResolutionAboveMinor != nil && *r.BoardResolutionAboveMinor < 0 {
		return bad("board_resolution_required_above_minor must be 0 or more")
	}
	r.LegalSourceRef = strings.TrimSpace(r.LegalSourceRef)
	if r.LegalSourceRef == "" {
		return bad("legal_source_ref is required")
	}
	if !isDate(r.EffectiveFrom) {
		return bad("effective_from must be YYYY-MM-DD")
	}
	if r.EffectiveTo != nil && (!isDate(*r.EffectiveTo) || *r.EffectiveTo < r.EffectiveFrom) {
		return bad("effective_to must be YYYY-MM-DD and not before effective_from")
	}
	return nil
}

// AuthorityInput is everything the evaluation looks at; nothing is read from anywhere else.
type AuthorityInput struct {
	ContractType  ContractType
	LegalEntityID string
	Currency      string
	TotalValue    float64
	ExecutedOn    string
	Signatories   []Signatory
	// BoardResolutionRef is stated by the submitter and is NOT verified against board-resolutions-svc.
	BoardResolutionRef string
}

// AuthorityEvaluation is the stored, explainable result.
type AuthorityEvaluation struct {
	Status         string   `json:"status"`
	ProfileID      string   `json:"profile_id,omitempty"`
	ProfileKey     string   `json:"profile_key,omitempty"`
	ProfileVersion int      `json:"profile_version,omitempty"`
	ValueMinor     *int64   `json:"value_minor,omitempty"`
	Currency       string   `json:"currency,omitempty"`
	SigningCount   int      `json:"own_entity_signatories"`
	Reasons        []string `json:"reasons"`
	// Not verified by the platform. Each is NOT_CHECKED / STATED_NOT_VERIFIED / NOT_APPLICABLE, never PASS.
	DelegationChain     string    `json:"delegation_chain"`
	RevocationAtSigning string    `json:"revocation_at_signing"`
	BoardResolution     string    `json:"board_resolution"`
	AggregateExposure   string    `json:"aggregate_exposure"`
	FX                  string    `json:"fx"`
	EvaluatedAt         time.Time `json:"evaluated_at"`
	// BoardResolutionCheck (D11) is set only when the profile required a board resolution and one was stated: the
	// result of resolving it through board-resolutions-svc. In shadow mode (REQUIRE_VERIFIED_BOARD_RESOLUTION=false)
	// it is recorded and the stated reference is still accepted; BoardResolutionEnforced says which mode applied.
	BoardResolutionCheck    *BoardResolutionVerification `json:"board_resolution_check,omitempty"`
	BoardResolutionEnforced bool                         `json:"board_resolution_enforced"`
}

// SelectAuthorityProfile picks the APPROVED profile of the contract's type, entity and currency that covers the date.
// ok=false with a reason when none applies; ambiguous=true when profiles exist for the entity and type but none for
// the contract's currency (or the currency is unstated).
func SelectAuthorityProfile(profiles []SigningAuthorityProfile, in AuthorityInput) (p *SigningAuthorityProfile, ambiguous bool) {
	var covering []*SigningAuthorityProfile
	for i := range profiles {
		q := &profiles[i]
		if q.Status == AuthorityProfileApproved && q.ContractType == in.ContractType && q.LegalEntityID == in.LegalEntityID && q.Covers(in.ExecutedOn) {
			covering = append(covering, q)
		}
	}
	if len(covering) == 0 {
		return nil, false
	}
	cur := strings.ToUpper(strings.TrimSpace(in.Currency))
	for _, q := range covering {
		if q.Currency == cur {
			return q, false
		}
	}
	return nil, true
}

// EvaluateAuthority decides whether the own-entity signatories had authority to bind the entity to this contract.
// It is pure: no clock, no I/O. A missing input that the profile needs stops execution (BLOCKED_MISSING_INPUT).
func EvaluateAuthority(p *SigningAuthorityProfile, in AuthorityInput, now time.Time) AuthorityEvaluation {
	ev := AuthorityEvaluation{
		ProfileID: p.ProfileID, ProfileKey: p.ProfileKey, ProfileVersion: p.ProfileVersion, Currency: p.Currency,
		Reasons: []string{}, DelegationChain: "NOT_CHECKED", RevocationAtSigning: "NOT_CHECKED",
		BoardResolution: "NOT_REQUIRED", AggregateExposure: "NOT_CHECKED", FX: "NOT_APPLICABLE_SINGLE_CURRENCY", EvaluatedAt: now.UTC(),
	}
	missing, short := false, false
	addMissing := func(code string) { missing = true; ev.Reasons = append(ev.Reasons, code) }
	addShort := func(code string) { short = true; ev.Reasons = append(ev.Reasons, code) }

	// Value: needed because the profile states limits. Currency must be stated and equal the profile's.
	cur := strings.ToUpper(strings.TrimSpace(in.Currency))
	var valueMinor int64
	valueKnown := false
	switch {
	case cur == "":
		addMissing(ReasonCurrencyMissing)
	case cur != p.Currency:
		addMissing(ReasonCurrencyAmbiguous)
	case in.TotalValue <= 0 || math.IsNaN(in.TotalValue) || math.IsInf(in.TotalValue, 0):
		addMissing(ReasonValueMissing)
	default:
		scaled := in.TotalValue * math.Pow10(p.MinorExponent)
		rounded := math.Round(scaled)
		if math.Abs(scaled-rounded) > 1e-6 || rounded > float64(math.MaxInt64/2) {
			addMissing(ReasonValueNotExact)
		} else {
			valueMinor, valueKnown = int64(rounded), true
			ev.ValueMinor = &valueMinor
		}
	}

	// Own-entity signatories: capacity and authority expiry at signing.
	allowed := map[string]bool{}
	for _, c := range p.AllowedCapacities {
		allowed[strings.ToLower(strings.TrimSpace(c))] = true
	}
	distinct := map[string]bool{}
	for _, s := range in.Signatories {
		if s.Party != "OWN_ENTITY" {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(s.PrincipalID))
		if key == "" {
			key = "name:" + strings.ToLower(strings.TrimSpace(s.Name))
		}
		distinct[key] = true
		if !allowed[strings.ToLower(strings.TrimSpace(s.Capacity))] {
			addShort(ReasonCapacityNotAllowed)
		}
		switch {
		case s.AuthorityValidTo == "" || !isDate(s.AuthorityValidTo):
			addMissing(ReasonAuthorityExpiryUnset)
		case s.AuthorityValidTo < in.ExecutedOn:
			addShort(ReasonAuthorityExpired)
		}
	}
	ev.SigningCount = len(distinct)
	if ev.SigningCount == 0 {
		addShort(ReasonNoOwnSignatory)
	}

	if valueKnown {
		switch {
		case valueMinor <= p.SingleSignerLimitMinor:
		case p.JointSignerLimitMinor != nil && valueMinor <= *p.JointSignerLimitMinor:
			if ev.SigningCount < *p.JointMinSignatories {
				addShort(ReasonJointSignatureNeeded)
			}
		default:
			addShort(ReasonAboveLimit)
		}
		if p.BoardResolutionAboveMinor != nil && valueMinor > *p.BoardResolutionAboveMinor {
			if strings.TrimSpace(in.BoardResolutionRef) == "" {
				ev.BoardResolution = "REQUIRED_NOT_STATED"
				addShort(ReasonBoardResolution)
			} else {
				ev.BoardResolution = "STATED_NOT_VERIFIED"
			}
		}
	}

	switch {
	case short:
		ev.Status = AuthorityInsufficient
	case missing:
		ev.Status = AuthorityBlockedInput
	default:
		ev.Status = AuthoritySufficient
	}
	ev.Reasons = dedupe(ev.Reasons)
	return ev
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
