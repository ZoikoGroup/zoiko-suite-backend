package domain

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// CTO directive Q15: the cadence of the internal encumbrance review is configurable under an approved policy.
//
// A review cadence is internal housekeeping. It is NOT a statutory period, and it never replaces, shifts or hides an
// actual renewal, licensing or office deadline: those live in ip_asset_deadlines, ip_assets.expires_on and their own
// sweeps, none of which read anything defined here. A review reminder is its own event kind (ip.review_due) and
// says so (internal_only, statutory=false). No tenant setting can reach a mandatory pack rule because no policy field
// feeds one.

// Cadence units.
const (
	CadenceMonths = "MONTHS"
	CadenceDays   = "DAYS"
)

// InternalDefaultReviewMonths is the platform's stated default review cadence. It applies only while no approved
// policy is in force for an asset. It is an internal default, not a statutory period.
const InternalDefaultReviewMonths = 12

// Cadence bases.
const (
	CadenceBasisPolicy          = "POLICY"
	CadenceBasisInternalDefault = "INTERNAL_DEFAULT"
)

// InternalDefaultNotice travels with every cadence that rests on the default.
const InternalDefaultNotice = "internal default of 12 months applies because no approved review-cadence policy is in force; it is not statutory"

// ReviewReminderKind labels the reminder so it is never mistaken for a deadline.
const ReviewReminderKind = "INTERNAL_REVIEW_REMINDER"

// Anchor kinds: what the cadence is counted from.
const (
	AnchorLastReview      = "LAST_REVIEW"
	AnchorPolicyEffective = "POLICY_EFFECTIVE"
	AnchorAssetCreated    = "ASSET_CREATED"
	// The legal date of the right itself, as the register states it (Q5(b)).
	AnchorLegalFiledOn      = "LEGAL_FILED_ON"
	AnchorLegalRegisteredOn = "LEGAL_REGISTERED_ON"
	// AnchorUnknown: no verified date to count from. The schedule carries review_required and no date.
	AnchorUnknown = "UNKNOWN"
)

// Legal anchor a policy asks for.
const (
	LegalAnchorNone         = "NONE"
	LegalAnchorFiledOn      = "FILED_ON"
	LegalAnchorRegisteredOn = "REGISTERED_ON"
)

// Schedule change outcomes.
const (
	OutcomeSet              = "SET"
	OutcomeMovedEarlier     = "MOVED_EARLIER"
	OutcomeMovedLater       = "MOVED_LATER"
	OutcomeUnchanged        = "UNCHANGED"
	OutcomePreservedOverdue = "PRESERVED_OVERDUE"
	OutcomeReviewCompleted  = "REVIEW_COMPLETED"
	// OutcomeReviewRequired: there is no verified anchor to count from, so there is no date. A review is required now.
	OutcomeReviewRequired = "REVIEW_REQUIRED"
)

// Schedule change kinds.
const (
	ChangeInitial         = "INITIAL"
	ChangeBackfill        = "BACKFILL"
	ChangeReviewCompleted = "REVIEW_COMPLETED"
	// Written by the sweep and at asset creation (Q5(d)), and by the recompute after a policy is retired (Q5(c)).
	ChangeAutoCreate           = "AUTO_CREATE"
	ChangeAutoRecompute        = "AUTO_RECOMPUTE"
	ChangeRetirementRecompute  = "RETIREMENT_RECOMPUTE"
)

// Stable error codes.
const (
	CodeIPReviewPolicyInvalid      = "ip_review_policy_invalid"
	CodeIPReviewPolicySelfApproval = "ip_review_policy_self_approval"
	CodeIPReviewPolicyNotDecidable = "ip_review_policy_not_decidable"
	CodeIPReviewPolicyConflict     = "ip_review_policy_conflict"
	CodeIPReviewPolicyNotInForce   = "ip_review_policy_not_in_force"
	CodeIPReviewInvalid            = "ip_review_invalid"
)

var ErrIPReviewPolicyNotFound = errors.New("IP review policy not found")

// IPReviewError is a refusal with a stable code; the handler maps Status.
type IPReviewError struct {
	Code    string
	Message string
	Status  int
}

func (e *IPReviewError) Error() string { return e.Message }

func ipReviewErr(status int, code, msg string) *IPReviewError {
	return &IPReviewError{Code: code, Message: msg, Status: status}
}

// NewIPReviewError builds a refusal for the store.
func NewIPReviewError(status int, code, msg string) error { return ipReviewErr(status, code, msg) }

// RiskTier values a tenant can state for an asset.
var riskTiers = map[string]bool{"LOW": true, "MEDIUM": true, "HIGH": true, "CRITICAL": true}

func ValidRiskTier(t string) bool { return riskTiers[t] }

var reviewPolicyKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{1,79}$`)

// IPReviewPolicy is one version of a review-cadence policy.
type IPReviewPolicy struct {
	PolicyID         string     `json:"policy_id"`
	TenantID         string     `json:"tenant_id"`
	PolicyKey        string     `json:"policy_key"`
	PolicyVersion    int        `json:"policy_version"`
	LegalEntityID    string     `json:"legal_entity_id,omitempty"`
	IPType           string     `json:"ip_type,omitempty"`
	RiskTier         string     `json:"risk_tier,omitempty"`
	Jurisdiction     string     `json:"jurisdiction,omitempty"`
	// LegalAnchor is the legal date the cadence counts from when the asset has it: NONE, FILED_ON or REGISTERED_ON.
	// Without that date the register creation date is used, and for an asset that pre-dates the policy a review is
	// required instead (Q5(b)).
	LegalAnchor      string     `json:"legal_anchor"`
	CadenceUnit      string     `json:"cadence_unit"`
	CadenceValue     int        `json:"cadence_value"`
	EffectiveFrom    string     `json:"effective_from"`
	Reason           string     `json:"reason"`
	Status           string     `json:"status"`
	AuthoredBy       string     `json:"authored_by"`
	AuthoredAt       time.Time  `json:"authored_at"`
	ApprovedBy       *string    `json:"approved_by,omitempty"`
	ApprovedAt       *time.Time `json:"approved_at,omitempty"`
	ApprovalNote     *string    `json:"approval_note,omitempty"`
	RetiredBy        *string    `json:"retired_by,omitempty"`
	RetiredAt        *time.Time `json:"retired_at,omitempty"`
	RetirementReason *string    `json:"retirement_reason,omitempty"`
	// SuccessorPolicyID or RetirementExceptionRef is set when an approved policy was retired (Q5(c)).
	SuccessorPolicyID      *string `json:"successor_policy_id,omitempty"`
	RetirementExceptionRef *string `json:"retirement_exception_ref,omitempty"`
	// RetirementRiskAcceptance is the stated (not verified) evidence behind a retirement by governed exception.
	RetirementRiskAcceptance *RiskAcceptance `json:"retirement_risk_acceptance,omitempty"`
	// CertificationScope says what approval means: an INTERNAL policy certification. It is never an external or regulator
	// certification; RegulatorVerificationStatus is the separate field for that and is NOT_VERIFIED here (directive L8).
	CertificationScope          string `json:"certification_scope"`
	RegulatorVerificationStatus string `json:"regulator_verification_status"`
	RowVersion       int64      `json:"row_version"`
	// Notice is always present: a review cadence is internal and never a statutory or mandatory-pack period.
	Notice string `json:"notice"`
}

// Directive L8 values.
const (
	CertificationScopeInternal    = "INTERNAL_POLICY_CERTIFICATION_ONLY"
	RegulatorVerificationNotDone  = "NOT_VERIFIED"
)

const PolicyNotice = "internal review cadence only: it does not change, replace or weaken any renewal, licensing, office or other mandatory pack deadline"

// Specificity ranks how narrowly a policy is scoped. A risk tier outranks an IP type, which outranks an entity, so a
// policy never needs a tie-break beyond effective_from.
func (p *IPReviewPolicy) Specificity() int {
	s := 0
	if p.LegalEntityID != "" {
		s += 1
	}
	if p.IPType != "" {
		s += 2
	}
	if p.RiskTier != "" {
		s += 4
	}
	if p.Jurisdiction != "" {
		s += 8
	}
	return s
}

// Matches reports whether the policy's scope covers the asset.
func (p *IPReviewPolicy) Matches(legalEntityID, ipType, riskTier string) bool {
	return p.MatchesAsset(legalEntityID, ipType, riskTier, "") && p.Jurisdiction == ""
}

// MatchesAsset is Matches with the asset's jurisdiction: a policy scoped to a jurisdiction covers only assets that state it.
func (p *IPReviewPolicy) MatchesAsset(legalEntityID, ipType, riskTier, jurisdiction string) bool {
	return (p.LegalEntityID == "" || p.LegalEntityID == legalEntityID) &&
		(p.IPType == "" || p.IPType == ipType) &&
		(p.RiskTier == "" || (riskTier != "" && p.RiskTier == riskTier)) &&
		(p.Jurisdiction == "" || (jurisdiction != "" && strings.EqualFold(p.Jurisdiction, jurisdiction)))
}

// CreateIPReviewPolicyRequest drafts a policy, or with an existing policy_key its next version.
type CreateIPReviewPolicyRequest struct {
	PolicyKey     string `json:"policy_key"`
	LegalEntityID string `json:"legal_entity_id,omitempty"`
	IPType        string `json:"ip_type,omitempty"`
	RiskTier      string `json:"risk_tier,omitempty"`
	Jurisdiction  string `json:"jurisdiction,omitempty"`
	LegalAnchor   string `json:"legal_anchor,omitempty"`
	CadenceUnit   string `json:"cadence_unit"`
	CadenceValue  int    `json:"cadence_value"`
	EffectiveFrom string `json:"effective_from"`
	Reason        string `json:"reason"`
	AuthoredBy    string `json:"authored_by,omitempty"`
}

// Build validates the request and returns the DRAFT policy it describes.
func (r *CreateIPReviewPolicyRequest) Build() (*IPReviewPolicy, error) {
	r.PolicyKey, r.Reason = strings.TrimSpace(r.PolicyKey), strings.TrimSpace(r.Reason)
	r.LegalEntityID = strings.TrimSpace(r.LegalEntityID)
	r.Jurisdiction = strings.ToUpper(strings.TrimSpace(r.Jurisdiction))
	r.LegalAnchor = strings.ToUpper(strings.TrimSpace(r.LegalAnchor))
	if r.LegalAnchor == "" {
		r.LegalAnchor = LegalAnchorNone
	}
	r.IPType, r.RiskTier, r.CadenceUnit = strings.ToUpper(strings.TrimSpace(r.IPType)), strings.ToUpper(strings.TrimSpace(r.RiskTier)), strings.ToUpper(strings.TrimSpace(r.CadenceUnit))
	bad := func(m string) (*IPReviewPolicy, error) { return nil, ipReviewErr(422, CodeIPReviewPolicyInvalid, m) }
	switch {
	case !reviewPolicyKeyRe.MatchString(r.PolicyKey):
		return bad("policy_key is required (2-80 characters: letters, digits, _ . : -)")
	case r.Reason == "":
		return bad("reason is required: a cadence is set for a stated reason")
	case r.IPType != "" && !IPType(r.IPType).Valid():
		return bad("ip_type is not a known IP type")
	case r.RiskTier != "" && !ValidRiskTier(r.RiskTier):
		return bad("risk_tier must be LOW, MEDIUM, HIGH or CRITICAL")
	case r.LegalAnchor != LegalAnchorNone && r.LegalAnchor != LegalAnchorFiledOn && r.LegalAnchor != LegalAnchorRegisteredOn:
		return bad("legal_anchor must be NONE, FILED_ON or REGISTERED_ON")
	case r.CadenceUnit != CadenceMonths && r.CadenceUnit != CadenceDays:
		return bad("cadence_unit must be MONTHS or DAYS")
	case r.CadenceUnit == CadenceMonths && (r.CadenceValue < 1 || r.CadenceValue > 120):
		return bad("cadence_value must be 1-120 for MONTHS")
	case r.CadenceUnit == CadenceDays && (r.CadenceValue < 1 || r.CadenceValue > 3660):
		return bad("cadence_value must be 1-3660 for DAYS")
	}
	if _, err := time.Parse("2006-01-02", r.EffectiveFrom); err != nil {
		return bad("effective_from is required (YYYY-MM-DD)")
	}
	return &IPReviewPolicy{PolicyKey: r.PolicyKey, LegalEntityID: r.LegalEntityID, IPType: r.IPType, RiskTier: r.RiskTier,
		Jurisdiction: r.Jurisdiction, LegalAnchor: r.LegalAnchor,
		CadenceUnit: r.CadenceUnit, CadenceValue: r.CadenceValue, EffectiveFrom: r.EffectiveFrom, Reason: r.Reason,
		AuthoredBy: r.AuthoredBy, Notice: PolicyNotice}, nil
}

// ResolveIPReviewPolicy picks the policy in force for an asset on a date from APPROVED policies: those whose scope
// covers the asset and whose effective_from has begun, the most specific first, then the latest effective_from, then the
// highest version. It returns nil when none applies (the internal default then applies).
func ResolveIPReviewPolicy(approved []IPReviewPolicy, legalEntityID, ipType, riskTier, date string) *IPReviewPolicy {
	return ResolveIPReviewPolicyFor(approved, legalEntityID, ipType, riskTier, "", date)
}

// ResolveIPReviewPolicyFor is ResolveIPReviewPolicy for an asset that may state a jurisdiction.
func ResolveIPReviewPolicyFor(approved []IPReviewPolicy, legalEntityID, ipType, riskTier, jurisdiction, date string) *IPReviewPolicy {
	var in []*IPReviewPolicy
	for i := range approved {
		p := &approved[i]
		if p.Status == "APPROVED" && p.EffectiveFrom <= date && p.MatchesAsset(legalEntityID, ipType, riskTier, jurisdiction) {
			in = append(in, p)
		}
	}
	if len(in) == 0 {
		return nil
	}
	sort.SliceStable(in, func(i, j int) bool {
		a, b := in[i], in[j]
		if a.Specificity() != b.Specificity() {
			return a.Specificity() > b.Specificity()
		}
		if a.EffectiveFrom != b.EffectiveFrom {
			return a.EffectiveFrom > b.EffectiveFrom
		}
		return a.PolicyVersion > b.PolicyVersion
	})
	return in[0]
}

// AddCadence adds a cadence to a date. Months clamp to the end of a shorter month (31 Jan + 1 month = 28/29 Feb), never
// spill into the next one.
func AddCadence(from time.Time, unit string, value int) time.Time {
	from = time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	if unit == CadenceDays {
		return from.AddDate(0, 0, value)
	}
	total := int(from.Month()) - 1 + value
	y, m := from.Year()+total/12, time.Month(total%12+1)
	d := from.Day()
	if last := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day(); d > last {
		d = last
	}
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// ReviewCadence is the cadence in effect for an asset and where it came from.
type ReviewCadence struct {
	Basis         string `json:"cadence_basis"`
	Unit          string `json:"cadence_unit"`
	Value         int    `json:"cadence_value"`
	PolicyID      string `json:"policy_id,omitempty"`
	PolicyKey     string `json:"policy_key,omitempty"`
	PolicyVersion int    `json:"policy_version,omitempty"`
	// Notice is set when the cadence is the internal default.
	Notice string `json:"notice,omitempty"`
}

// CadenceFor returns the cadence of a resolved policy, or the labelled internal default when p is nil.
func CadenceFor(p *IPReviewPolicy) ReviewCadence {
	if p == nil {
		return ReviewCadence{Basis: CadenceBasisInternalDefault, Unit: CadenceMonths, Value: InternalDefaultReviewMonths, Notice: InternalDefaultNotice}
	}
	return ReviewCadence{Basis: CadenceBasisPolicy, Unit: p.CadenceUnit, Value: p.CadenceValue, PolicyID: p.PolicyID, PolicyKey: p.PolicyKey, PolicyVersion: p.PolicyVersion}
}

// DecideNextReview applies a freshly computed next-review date to the stored one (old is "" when there is none).
// It never rewrites a date that is already past: an overdue review stays overdue (and visible) until it is done, so a
// longer cadence cannot silently push it into the future. A date still ahead may move earlier or later.
func DecideNextReview(old, computed, today string) (applied, outcome string) {
	switch {
	case old == "":
		return computed, OutcomeSet
	case old < today:
		if computed == old {
			return old, OutcomeUnchanged
		}
		return old, OutcomePreservedOverdue
	case computed < old:
		return computed, OutcomeMovedEarlier
	case computed > old:
		return computed, OutcomeMovedLater
	}
	return old, OutcomeUnchanged
}

// IPReviewSchedule is an asset's current review schedule.
type IPReviewSchedule struct {
	TenantID       string `json:"tenant_id"`
	AssetID        string `json:"asset_id"`
	// NextReviewOn and AnchorOn are empty when ReviewRequired is true: there is no verified anchor, so no date is invented.
	NextReviewOn   string `json:"next_review_on,omitempty"`
	AnchorOn       string `json:"anchor_on,omitempty"`
	AnchorKind     string `json:"anchor_kind"`
	ReviewCycle    int    `json:"review_cycle"`
	LastReviewedOn string `json:"last_reviewed_on,omitempty"`
	LastReviewedBy string `json:"last_reviewed_by,omitempty"`
	ReviewCadence
	RiskTier string `json:"risk_tier,omitempty"`
	// ReviewRequired: a review is due now and the schedule has no date because no verified anchor exists (Q5(b)).
	ReviewRequired       bool   `json:"review_required"`
	ReviewRequiredReason string `json:"review_required_reason,omitempty"`
	// Floor: what a certified pack says about this asset, and whether it set the date. PackRequirement is
	// CERTIFIED_CONSTRAINT, NONE_DECLARED or UNKNOWN (no certified pack record was found: it is not assumed to be none).
	PackRequirement  string `json:"pack_requirement"`
	FloorBinding     bool   `json:"floor_binding"`
	FloorConstraint  string `json:"floor_constraint_id,omitempty"`
	FloorPackID      string `json:"floor_pack_id,omitempty"`
	FloorPackVersion string `json:"floor_pack_version,omitempty"`
	Overdue    bool   `json:"overdue"`
	RowVersion int64  `json:"row_version"`
	// Stored is false when this is a preview computed from the policy in force, not yet written.
	Stored bool `json:"stored"`
	// Kind and Statutory say what this date is: an internal reminder, never a statutory deadline.
	Kind      string `json:"kind"`
	Statutory bool   `json:"statutory"`
}

// IPReviewScheduleChange is one append-only record of a schedule change.
type IPReviewScheduleChange struct {
	ChangeID              string    `json:"change_id"`
	AssetID               string    `json:"asset_id"`
	ChangeKind            string    `json:"change_kind"`
	Outcome               string    `json:"outcome"`
	PreviousNextReview    string    `json:"previous_next_review,omitempty"`
	ComputedNextReview    string    `json:"computed_next_review,omitempty"`
	AppliedNextReview     string    `json:"applied_next_review,omitempty"`
	AnchorKind            string    `json:"anchor_kind,omitempty"`
	AnchorOn              string    `json:"anchor_on,omitempty"`
	FloorBinding          bool      `json:"floor_binding"`
	FloorConstraintID     string    `json:"floor_constraint_id,omitempty"`
	WasOverdue            bool      `json:"was_overdue"`
	PreviousPolicyID      string    `json:"previous_policy_id,omitempty"`
	PreviousPolicyVersion int       `json:"previous_policy_version,omitempty"`
	PreviousBasis         string    `json:"previous_basis,omitempty"`
	NewPolicyID           string    `json:"new_policy_id,omitempty"`
	NewPolicyVersion      int       `json:"new_policy_version,omitempty"`
	NewBasis              string    `json:"new_basis"`
	CadenceUnit           string    `json:"cadence_unit"`
	CadenceValue          int       `json:"cadence_value"`
	Reason                string    `json:"reason"`
	ActorID               string    `json:"actor_id"`
	OccurredAt            time.Time `json:"occurred_at"`
}

// IPReviewPolicyHistory is one append-only record of a policy action.
type IPReviewPolicyHistory struct {
	HistoryID     string                 `json:"history_id"`
	PolicyID      string                 `json:"policy_id"`
	PolicyKey     string                 `json:"policy_key"`
	PolicyVersion int                    `json:"policy_version"`
	Action        string                 `json:"action"`
	ActorID       string                 `json:"actor_id"`
	Reason        string                 `json:"reason"`
	Snapshot      map[string]interface{} `json:"snapshot"`
	OccurredAt    time.Time              `json:"occurred_at"`
}

// BackfillIPReviewRequest recomputes the next-review dates of the assets a policy now governs.
type BackfillIPReviewRequest struct {
	Reason string `json:"reason"`
	// Limit is how many assets one call examines (default 500, at most 5000). AfterAssetID continues from next_cursor.
	Limit        int    `json:"limit,omitempty"`
	AfterAssetID string `json:"after_asset_id,omitempty"`
	DryRun       bool   `json:"dry_run,omitempty"`
}

func (r *BackfillIPReviewRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	switch {
	case r.Reason == "":
		return ipReviewErr(422, CodeIPReviewInvalid, "reason is required: a backfill is run for a stated reason")
	case r.Limit < 0 || r.Limit > 5000:
		return ipReviewErr(422, CodeIPReviewInvalid, "limit must be between 1 and 5000")
	}
	if r.Limit == 0 {
		r.Limit = 500
	}
	return nil
}

// BackfillIPReviewResult summarises a backfill call.
type BackfillIPReviewResult struct {
	PolicyID      string `json:"policy_id"`
	PolicyKey     string `json:"policy_key"`
	PolicyVersion int    `json:"policy_version"`
	DryRun        bool   `json:"dry_run"`
	Examined      int    `json:"examined"`
	// Governed: assets whose policy in force is this one. Skipped*: assets left alone and why.
	Governed           int `json:"governed"`
	Created            int `json:"created"`
	MovedEarlier       int `json:"moved_earlier"`
	MovedLater         int `json:"moved_later"`
	ReviewRequired     int `json:"review_required"`
	PreservedOverdue   int `json:"preserved_overdue"`
	Unchanged          int `json:"unchanged"`
	SkippedOtherPolicy int `json:"skipped_other_policy"`
	SkippedEndedAsset  int `json:"skipped_ended_asset"`
	BecameOverdue      int `json:"became_overdue"`
	// NextCursor is the after_asset_id for the next call; empty when every candidate has been examined.
	NextCursor string                   `json:"next_cursor,omitempty"`
	Changes    []IPReviewScheduleChange `json:"changes"`
	Notice     string                   `json:"notice"`
}

// RecordIPReviewRequest records that a review was done.
type RecordIPReviewRequest struct {
	ReviewedOn string `json:"reviewed_on"`
	Note       string `json:"note"`
}

func (r *RecordIPReviewRequest) Validate(today string) error {
	r.Note = strings.TrimSpace(r.Note)
	if _, err := time.Parse("2006-01-02", r.ReviewedOn); err != nil {
		return ipReviewErr(422, CodeIPReviewInvalid, "reviewed_on is required (YYYY-MM-DD)")
	}
	if r.ReviewedOn > today {
		return ipReviewErr(422, CodeIPReviewInvalid, "reviewed_on cannot be in the future")
	}
	if r.Note == "" {
		return ipReviewErr(422, CodeIPReviewInvalid, "note is required: say what was reviewed")
	}
	return nil
}

// SetIPRiskTierRequest states an asset's risk tier.
type SetIPRiskTierRequest struct {
	RiskTier string `json:"risk_tier"`
	Reason   string `json:"reason"`
}

func (r *SetIPRiskTierRequest) Validate() error {
	r.RiskTier, r.Reason = strings.ToUpper(strings.TrimSpace(r.RiskTier)), strings.TrimSpace(r.Reason)
	if !ValidRiskTier(r.RiskTier) {
		return ipReviewErr(422, CodeIPReviewInvalid, "risk_tier must be LOW, MEDIUM, HIGH or CRITICAL")
	}
	if r.Reason == "" {
		return ipReviewErr(422, CodeIPReviewInvalid, "reason is required")
	}
	return nil
}

// IPReviewLiveStatus reports whether an asset's status still calls for reviews.
func IPReviewLiveStatus(s IPStatus) bool { return !s.Final() }

func (p *IPReviewPolicy) String() string {
	return fmt.Sprintf("%s v%d", p.PolicyKey, p.PolicyVersion)
}
