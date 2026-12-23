package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// CTO round 2 directive, Q5. The pieces that decide a review schedule, kept pure so they can be tested without a database.
//
//   (a) Floor: a certified mandatory pack constraint dominates any internal policy. A tenant may review more often,
//       never less often. A jurisdiction with no certified record is UNKNOWN, which is not the same as "none".
//   (b) Anchor: a cadence counts from a legal date when the policy asks for one and the asset has it; otherwise from the
//       register creation date; an asset that pre-dates the policy and has no legal date gets review_required, not a date.
//   (c) Retirement: needs a successor in force or a recorded exception, an impact preview and an independent actor.

// Pack requirement statuses.
const (
	PackRequirementConstraint   = "CERTIFIED_CONSTRAINT"
	PackRequirementNoneDeclared = "NONE_DECLARED"
	PackRequirementUnknown      = "UNKNOWN"
)

// Pack constraint requirements and statuses.
const (
	PackRequireMaxInterval  = "MAX_INTERVAL"
	PackRequireNone         = "NONE_REQUIRED"
	PackConstraintAnyJuris  = "*"
	PackStatusDraft         = "DRAFT"
	PackStatusCertified     = "CERTIFIED"
	PackStatusRetired       = "RETIRED"
	PackNotice              = "mandatory-pack floor: an internal policy may review more often than this, never less often; it is not a renewal or licensing deadline"
	CodePackConstraintBad   = "ip_review_pack_constraint_invalid"
	CodePackSelfCertify     = "ip_review_pack_constraint_self_certification"
	CodePackNotDecidable    = "ip_review_pack_constraint_not_decidable"
	CodePackConflict        = "ip_review_pack_constraint_conflict"
	CodePolicyBelowFloor    = "ip_review_policy_below_pack_floor"
	CodePackRequirementNone = "ip_review_pack_requirement_unknown"
	// Retirement.
	CodeRetirementBlocked     = "ip_review_retirement_blocked"
	CodeRetirementImpactStale = "ip_review_retirement_impact_changed"
	CodeRetirementNotIndep    = "ip_review_retirement_not_independent"
	// Directive L9/L10 (ZS-LEG-DEC-055).
	CodeRetirementNotHuman        = "ip_review_retirement_actor_not_canonical_human"
	CodeRetirementSuccessorLate   = "ip_review_successor_not_in_force"
	CodeRetirementExceptionBad    = "ip_review_retirement_exception_invalid"
	// Directive L8/S10: approval needs a pack whose lookup in jurisdiction-rules-svc was VERIFIED.
	CodePackNotValidated = "ip_review_pack_not_validated"
)

// IsRetirementBlock reports whether code is one of the "retirement blocked" refusals that raise the blocked-action event.
func IsRetirementBlock(code string) bool {
	return code == CodeRetirementBlocked || code == CodeRetirementSuccessorLate || code == CodeRetirementExceptionBad
}

// RiskAcceptance is the signed risk acceptance behind a governed retirement exception (directive L10). It is stored as
// stated evidence: the platform does not verify the signature, so SignatureVerification is always NOT_CHECKED. An
// exception can never waive a legal requirement: the pack floor still applies to every schedule that is recomputed.
type RiskAcceptance struct {
	ExceptionRef         string   `json:"exception_ref"`
	RiskAcceptanceRef    string   `json:"risk_acceptance_ref"`
	AcceptedBy           string   `json:"accepted_by"`
	ExpiresOn            string   `json:"expires_on"`
	CompensatingControls []string `json:"compensating_controls"`
	SignatureVerification string  `json:"signature_verification"`
	WaivesLaw            bool     `json:"waives_law"`
}

// ExceptionNotice travels with every exception route response.
const ExceptionNotice = "a governed exception defers a successor; it does not waive any statutory, pack or other mandatory requirement, which still bind every schedule"

var ErrIPReviewPackConstraintNotFound = fmt.Errorf("IP review pack constraint not found")

// IPReviewPackConstraint is one version of what a certified mandatory pack says about reviewing an asset.
type IPReviewPackConstraint struct {
	ConstraintID      string     `json:"constraint_id"`
	TenantID          string     `json:"tenant_id"`
	ConstraintKey     string     `json:"constraint_key"`
	ConstraintVersion int        `json:"constraint_version"`
	Jurisdiction      string     `json:"jurisdiction"`
	IPType            string     `json:"ip_type,omitempty"`
	Requirement       string     `json:"requirement"`
	MaxUnit           string     `json:"max_unit,omitempty"`
	MaxValue          int        `json:"max_value,omitempty"`
	RequiredAnchor    string     `json:"required_anchor,omitempty"`
	PackID            string     `json:"pack_id"`
	PackVersion       string     `json:"pack_version"`
	LegalSourceRef    string     `json:"legal_source_ref"`
	EffectiveFrom     string     `json:"effective_from"`
	Status            string     `json:"status"`
	AuthoredBy        string     `json:"authored_by"`
	AuthoredAt        time.Time  `json:"authored_at"`
	CertifiedBy       *string    `json:"certified_by,omitempty"`
	CertifiedAt       *time.Time `json:"certified_at,omitempty"`
	CertificationNote *string    `json:"certification_note,omitempty"`
	RetiredBy         *string    `json:"retired_by,omitempty"`
	RetiredAt         *time.Time `json:"retired_at,omitempty"`
	RetirementReason  *string    `json:"retirement_reason,omitempty"`
	RowVersion        int64      `json:"row_version"`
	Notice            string     `json:"notice"`
	// PackLookupStatus is VERIFIED only when jurisdiction-rules-svc confirmed the pack at certification (directive S10);
	// NOT_CHECKED otherwise, including every constraint certified before the lookup existed.
	PackLookupStatus string          `json:"pack_lookup_status"`
	PackLookupDetail json.RawMessage `json:"pack_lookup_detail,omitempty"`
	PackLookupAt     *time.Time      `json:"pack_lookup_at,omitempty"`
}

// CreateIPReviewPackConstraintRequest drafts a constraint, or with an existing constraint_key its next version.
type CreateIPReviewPackConstraintRequest struct {
	ConstraintKey  string `json:"constraint_key"`
	Jurisdiction   string `json:"jurisdiction"`
	IPType         string `json:"ip_type,omitempty"`
	Requirement    string `json:"requirement"`
	MaxUnit        string `json:"max_unit,omitempty"`
	MaxValue       int    `json:"max_value,omitempty"`
	RequiredAnchor string `json:"required_anchor,omitempty"`
	PackID         string `json:"pack_id"`
	PackVersion    string `json:"pack_version"`
	LegalSourceRef string `json:"legal_source_ref"`
	EffectiveFrom  string `json:"effective_from"`
	AuthoredBy     string `json:"authored_by,omitempty"`
}

// Build validates the request and returns the DRAFT constraint it describes. The pack id and version are never defaulted
// or guessed: the content owner supplies them from the certified pack.
func (r *CreateIPReviewPackConstraintRequest) Build() (*IPReviewPackConstraint, error) {
	r.ConstraintKey, r.PackID, r.PackVersion = strings.TrimSpace(r.ConstraintKey), strings.TrimSpace(r.PackID), strings.TrimSpace(r.PackVersion)
	r.LegalSourceRef = strings.TrimSpace(r.LegalSourceRef)
	r.Jurisdiction, r.IPType = strings.ToUpper(strings.TrimSpace(r.Jurisdiction)), strings.ToUpper(strings.TrimSpace(r.IPType))
	r.Requirement, r.MaxUnit = strings.ToUpper(strings.TrimSpace(r.Requirement)), strings.ToUpper(strings.TrimSpace(r.MaxUnit))
	r.RequiredAnchor = strings.ToUpper(strings.TrimSpace(r.RequiredAnchor))
	bad := func(m string) (*IPReviewPackConstraint, error) {
		return nil, ipReviewErr(422, CodePackConstraintBad, m)
	}
	switch {
	case !reviewPolicyKeyRe.MatchString(r.ConstraintKey):
		return bad("constraint_key is required (2-80 characters: letters, digits, _ . : -)")
	case r.Jurisdiction == "":
		return bad("jurisdiction is required (use * when the requirement is the same everywhere)")
	case r.PackID == "" || r.PackVersion == "":
		return bad("pack_id and pack_version are required: a constraint must come from a certified pack, with its version")
	case r.LegalSourceRef == "":
		return bad("legal_source_ref is required")
	case r.IPType != "" && !IPType(r.IPType).Valid():
		return bad("ip_type is not a known IP type")
	case r.Requirement != PackRequireMaxInterval && r.Requirement != PackRequireNone:
		return bad("requirement must be MAX_INTERVAL or NONE_REQUIRED")
	case r.RequiredAnchor != "" && r.RequiredAnchor != LegalAnchorFiledOn && r.RequiredAnchor != LegalAnchorRegisteredOn:
		return bad("required_anchor must be FILED_ON or REGISTERED_ON")
	}
	if r.Requirement == PackRequireMaxInterval {
		switch {
		case r.MaxUnit != CadenceMonths && r.MaxUnit != CadenceDays:
			return bad("max_unit must be MONTHS or DAYS")
		case r.MaxUnit == CadenceMonths && (r.MaxValue < 1 || r.MaxValue > 120):
			return bad("max_value must be 1-120 for MONTHS")
		case r.MaxUnit == CadenceDays && (r.MaxValue < 1 || r.MaxValue > 3660):
			return bad("max_value must be 1-3660 for DAYS")
		}
	} else if r.MaxUnit != "" || r.MaxValue != 0 || r.RequiredAnchor != "" {
		return bad("NONE_REQUIRED carries no interval and no anchor")
	}
	if _, err := time.Parse("2006-01-02", r.EffectiveFrom); err != nil {
		return bad("effective_from is required (YYYY-MM-DD)")
	}
	return &IPReviewPackConstraint{ConstraintKey: r.ConstraintKey, Jurisdiction: r.Jurisdiction, IPType: r.IPType, Requirement: r.Requirement,
		MaxUnit: r.MaxUnit, MaxValue: r.MaxValue, RequiredAnchor: r.RequiredAnchor, PackID: r.PackID, PackVersion: r.PackVersion,
		LegalSourceRef: r.LegalSourceRef, EffectiveFrom: r.EffectiveFrom, AuthoredBy: r.AuthoredBy, Notice: PackNotice}, nil
}

func (c *IPReviewPackConstraint) specificity() int {
	s := 0
	if c.Jurisdiction != PackConstraintAnyJuris {
		s += 2
	}
	if c.IPType != "" {
		s++
	}
	return s
}

// PackRequirement is what the certified packs say about one asset.
type PackRequirement struct {
	Status     string
	Constraint *IPReviewPackConstraint
}

// ResolvePackRequirement picks the certified constraint in force for a jurisdiction and IP type on a date: the most
// specific, then the latest effective_from, then the highest version. With no certified record the status is UNKNOWN.
func ResolvePackRequirement(certified []IPReviewPackConstraint, jurisdiction, ipType, date string) PackRequirement {
	var in []*IPReviewPackConstraint
	for i := range certified {
		c := &certified[i]
		if c.Status != PackStatusCertified || c.EffectiveFrom > date {
			continue
		}
		if c.Jurisdiction != PackConstraintAnyJuris && !strings.EqualFold(c.Jurisdiction, jurisdiction) {
			continue
		}
		if c.IPType != "" && c.IPType != ipType {
			continue
		}
		in = append(in, c)
	}
	if len(in) == 0 {
		return PackRequirement{Status: PackRequirementUnknown}
	}
	sort.SliceStable(in, func(i, j int) bool {
		a, b := in[i], in[j]
		if a.specificity() != b.specificity() {
			return a.specificity() > b.specificity()
		}
		if a.EffectiveFrom != b.EffectiveFrom {
			return a.EffectiveFrom > b.EffectiveFrom
		}
		return a.ConstraintVersion > b.ConstraintVersion
	})
	if in[0].Requirement == PackRequireNone {
		return PackRequirement{Status: PackRequirementNoneDeclared, Constraint: in[0]}
	}
	return PackRequirement{Status: PackRequirementConstraint, Constraint: in[0]}
}

// cadenceDaysRange is the shortest and longest the cadence can be in days (months have 28 to 31 days).
func cadenceDaysRange(unit string, value int) (min, max int) {
	if unit == CadenceDays {
		return value, value
	}
	return value * 28, value * 31
}

// LooserThanFloor reports whether a policy cadence is clearly longer than the pack's maximum interval. It is deliberately
// conservative (it says so only when even the shortest reading of the policy exceeds the longest reading of the floor);
// the floor is applied again, exactly, on every date computed.
func LooserThanFloor(unit string, value int, c *IPReviewPackConstraint) bool {
	if c == nil || c.Requirement != PackRequireMaxInterval {
		return false
	}
	pmin, _ := cadenceDaysRange(unit, value)
	_, fmax := cadenceDaysRange(c.MaxUnit, c.MaxValue)
	return pmin > fmax
}

// ScheduleComputation is the outcome of working out an asset's next review.
type ScheduleComputation struct {
	AnchorOn       string
	AnchorKind     string
	ReviewRequired bool
	Reason         string
	Next           string
	FloorBinding   bool
	Pack           PackRequirement
	Cadence        ReviewCadence
}

// RequiredReason values.
const (
	ReasonPackAnchorNotOnRecord   = "PACK_REQUIRED_ANCHOR_NOT_ON_RECORD"
	ReasonPreExistingNoLegalDate  = "PRE_EXISTING_ASSET_NO_VERIFIED_ORIGINAL_DATE"
	ReasonPackAnchorNotOnRecordTx = "the certified pack fixes the anchor date and the register does not hold it"
	ReasonPreExistingTx           = "the asset was in the register before this policy took effect and has no verified original date to count from"
)

// NextFromAnchor adds the cadence to an anchor and applies the pack floor: the earlier of the two dates wins.
func NextFromAnchor(anchor time.Time, cad ReviewCadence, pack PackRequirement) (next string, floorBinding bool) {
	n := AddCadence(anchor, cad.Unit, cad.Value)
	if pack.Constraint != nil && pack.Constraint.Requirement == PackRequireMaxInterval {
		f := AddCadence(anchor, pack.Constraint.MaxUnit, pack.Constraint.MaxValue)
		if f.Before(n) {
			return f.Format("2006-01-02"), true
		}
	}
	return n.Format("2006-01-02"), false
}

// ComputeSchedule works out the schedule of an asset that has none yet, or is being re-evaluated: the anchor, the
// floor and the next review date, or review_required when no verified anchor exists. It never invents a date.
func ComputeSchedule(a *IPAsset, pol *IPReviewPolicy, pack PackRequirement) ScheduleComputation {
	out := ScheduleComputation{Pack: pack, Cadence: CadenceFor(pol)}
	created := a.CreatedAt.UTC().Format("2006-01-02")

	wanted, packFixed := LegalAnchorNone, false
	if pol != nil {
		wanted = pol.LegalAnchor
	}
	if pack.Constraint != nil && pack.Constraint.RequiredAnchor != "" {
		wanted, packFixed = pack.Constraint.RequiredAnchor, true
	}
	legal, kind := "", ""
	switch wanted {
	case LegalAnchorFiledOn:
		legal, kind = a.FiledOn, AnchorLegalFiledOn
	case LegalAnchorRegisteredOn:
		legal, kind = a.RegisteredOn, AnchorLegalRegisteredOn
	}
	switch {
	case legal != "":
		out.AnchorOn, out.AnchorKind = legal, kind
	case packFixed:
		// A fixed anchor restriction of a mandatory pack is not replaced by the creation date.
		out.AnchorKind, out.ReviewRequired, out.Reason = AnchorUnknown, true, ReasonPackAnchorNotOnRecord
		return out
	case pol != nil && created < pol.EffectiveFrom:
		// The asset was already in the register when the policy took effect. Counting from the policy date would be a
		// reset, and the creation date is not its original date: a review is required now.
		out.AnchorKind, out.ReviewRequired, out.Reason = AnchorUnknown, true, ReasonPreExistingNoLegalDate
		return out
	default:
		out.AnchorOn, out.AnchorKind = created, AnchorAssetCreated
	}
	t, err := time.Parse("2006-01-02", out.AnchorOn)
	if err != nil {
		out.AnchorOn, out.AnchorKind, out.ReviewRequired, out.Reason = "", AnchorUnknown, true, ReasonPreExistingNoLegalDate
		return out
	}
	out.Next, out.FloorBinding = NextFromAnchor(t, out.Cadence, pack)
	return out
}

// ---- retirement (Q5(c)) ----

// RetireIPReviewPolicyRequest retires a policy.
type RetireIPReviewPolicyRequest struct {
	Reason string `json:"reason"`
	// SuccessorPolicyID names an APPROVED policy already in force that takes over; or ExceptionRef records a governed
	// exception (the assets then fall back to the next policy in force, or the labelled internal default). Exactly one.
	SuccessorPolicyID string `json:"successor_policy_id,omitempty"`
	ExceptionRef      string `json:"exception_ref,omitempty"`
	// ImpactDigest is the digest of the impact preview the retirer reviewed. A different preview is refused.
	ImpactDigest string `json:"impact_digest"`
	RetiredBy    string `json:"retired_by,omitempty"`
	// The governed exception route (L10) needs all four: the signed risk acceptance reference, who accepted the risk
	// (not the retirer), an expiry in the future, and the compensating controls. A future-dated successor may only be
	// named together with an exception.
	RiskAcceptanceRef    string   `json:"risk_acceptance_ref,omitempty"`
	RiskAcceptedBy       string   `json:"risk_accepted_by,omitempty"`
	ExceptionExpiresOn   string   `json:"exception_expires_on,omitempty"`
	CompensatingControls []string `json:"compensating_controls,omitempty"`
	// WaivesLaw must be absent or false: an exception cannot waive a legal requirement (L10).
	WaivesLaw bool `json:"waives_law,omitempty"`
}

func (r *RetireIPReviewPolicyRequest) Validate() error {
	r.Reason, r.SuccessorPolicyID, r.ExceptionRef = strings.TrimSpace(r.Reason), strings.TrimSpace(r.SuccessorPolicyID), strings.TrimSpace(r.ExceptionRef)
	r.ImpactDigest = strings.TrimSpace(r.ImpactDigest)
	switch {
	case r.Reason == "":
		return ipReviewErr(422, CodeIPReviewPolicyInvalid, "reason is required to retire a review policy")
	case r.SuccessorPolicyID == "" && r.ExceptionRef == "":
		return ipReviewErr(422, CodeRetirementBlocked, "a policy is retired with a successor policy in force or a recorded governed exception; neither was given, so the retirement is blocked")
	case r.ImpactDigest == "":
		return ipReviewErr(422, CodeRetirementBlocked, "impact_digest is required: read the retirement impact preview first and send its digest")
	}
	return nil
}

// ValidateException checks the governed-exception evidence when an exception_ref is given, and refuses exception fields
// without one. retirer is the acting principal; the risk acceptor must be somebody else. today is YYYY-MM-DD.
func (r *RetireIPReviewPolicyRequest) ValidateException(today, retirer string) (*RiskAcceptance, error) {
	r.RiskAcceptanceRef, r.RiskAcceptedBy, r.ExceptionExpiresOn = strings.TrimSpace(r.RiskAcceptanceRef), strings.TrimSpace(r.RiskAcceptedBy), strings.TrimSpace(r.ExceptionExpiresOn)
	var controls []string
	for _, c := range r.CompensatingControls {
		if c = strings.TrimSpace(c); c != "" {
			controls = append(controls, c)
		}
	}
	r.CompensatingControls = controls
	bad := func(m string) (*RiskAcceptance, error) { return nil, ipReviewErr(422, CodeRetirementExceptionBad, m) }
	if r.WaivesLaw {
		return bad("an exception cannot waive a legal requirement")
	}
	if r.ExceptionRef == "" {
		if r.RiskAcceptanceRef != "" || r.RiskAcceptedBy != "" || r.ExceptionExpiresOn != "" || len(controls) > 0 {
			return bad("risk acceptance fields are only valid with exception_ref")
		}
		return nil, nil
	}
	switch {
	case r.RiskAcceptanceRef == "":
		return bad("risk_acceptance_ref is required: the signed risk acceptance behind the exception")
	case r.RiskAcceptedBy == "":
		return bad("risk_accepted_by is required: who signed the risk acceptance")
	case SameSubject(r.RiskAcceptedBy, retirer):
		return bad("the risk must be accepted by someone other than the person retiring the policy")
	case len(controls) == 0:
		return bad("compensating_controls is required: say what covers the gap while the exception lasts")
	}
	exp, err := time.Parse("2006-01-02", r.ExceptionExpiresOn)
	if err != nil {
		return bad("exception_expires_on is required (YYYY-MM-DD): an exception always expires")
	}
	if t, terr := time.Parse("2006-01-02", today); terr == nil && !exp.After(t) {
		return bad("exception_expires_on must be in the future")
	}
	return &RiskAcceptance{ExceptionRef: r.ExceptionRef, RiskAcceptanceRef: r.RiskAcceptanceRef, AcceptedBy: r.RiskAcceptedBy,
		ExpiresOn: r.ExceptionExpiresOn, CompensatingControls: controls, SignatureVerification: "NOT_CHECKED"}, nil
}

// RetirementImpact is the preview of what retiring a policy changes. It writes nothing.
type RetirementImpact struct {
	PolicyID          string `json:"policy_id"`
	PolicyKey         string `json:"policy_key"`
	PolicyVersion     int    `json:"policy_version"`
	PolicyRowVersion  int64  `json:"policy_row_version"`
	Status            string `json:"status"`
	GovernedSchedules int    `json:"governed_schedules"`
	OverdueSchedules  int    `json:"overdue_schedules"`
	// Successor fields are set when a successor or exception was named in the preview request.
	SuccessorPolicyID      string `json:"successor_policy_id,omitempty"`
	SuccessorInForce       bool   `json:"successor_in_force"`
	SuccessorCoversScope   bool   `json:"successor_covers_scope"`
	ExceptionRef           string `json:"exception_ref,omitempty"`
	// ExceptionRoute is true when a future-dated successor is accepted only because a governed exception was named.
	ExceptionRoute         bool   `json:"exception_route"`
	BlockedCode            string `json:"blocked_code,omitempty"`
	Blocked                bool   `json:"blocked"`
	BlockedReason          string `json:"blocked_reason,omitempty"`
	Preserves              string `json:"preserves"`
	Digest                 string `json:"digest"`
}

const RetirementPreserves = "overdue reviews stay overdue, completed reviews and the change log are kept, and no schedule is reset or cancelled because of the retirement"

// ComputeImpactDigest binds a preview to the policy version, the successor or exception and the counts it was shown with.
func (i *RetirementImpact) ComputeImpactDigest() string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%s|%s|%d|%d", i.PolicyID, i.PolicyRowVersion, i.SuccessorPolicyID, i.ExceptionRef, i.GovernedSchedules, i.OverdueSchedules)))
	return hex.EncodeToString(h[:16])
}

// SuccessorCovers reports whether a successor's scope is at least as wide as the retiring policy's on every dimension.
func SuccessorCovers(succ, old *IPReviewPolicy) bool {
	wide := func(s, o string) bool { return s == "" || strings.EqualFold(s, o) }
	return wide(succ.LegalEntityID, old.LegalEntityID) && wide(succ.IPType, old.IPType) &&
		wide(succ.RiskTier, old.RiskTier) && wide(succ.Jurisdiction, old.Jurisdiction)
}
