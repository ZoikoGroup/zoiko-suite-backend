package domain

// LEG-12 licence / permit deadline evaluation (CTO directive Q8, Q9; migration 000021).
//
// A certified deadline is never guessed. It is derived only from
//
//   - authoritative LEG-10 permit facts (a PermitFacts read from the permits register),
//   - a governed applicability decision (this service),
//   - a certified rule resolution from the rule pack (RuleResolution, read from jurisdiction-rules-svc through a port), and
//   - the REF-10 calendar version the rule names (CalendarVersion).
//
// Nothing a tenant sends can supply or override any of those: the request carries identifiers only.
// When any input is missing, provisional or ambiguous the result is NOT_CONFIGURED, NOT_CHECKED or BLOCKED, an assigned
// action is raised, and NO due instant exists. A correction of the permit or a change of the rule version creates a
// successor evaluation; the earlier one is kept (append-only).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Evaluation results. CERTIFIED is the only result that carries a due instant.
const (
	DeadlineCertified     = "CERTIFIED"
	DeadlineNotConfigured = "NOT_CONFIGURED" // a required rule, calendar, fact or connector is missing
	DeadlineNotChecked    = "NOT_CHECKED"    // nothing certified was checked (no certified pack, provisional facts): never "checked"
	DeadlineBlocked       = "BLOCKED"        // inputs contradict each other or are ambiguous
)

// DeadlineResults is the set of valid results.
var DeadlineResults = map[string]bool{DeadlineCertified: true, DeadlineNotConfigured: true, DeadlineNotChecked: true, DeadlineBlocked: true}

// CertificationLegacy marks a licence evaluation stored before 000021: recorded verbatim, never certified as a clock.
const CertificationLegacy = "LEGACY_UNVERIFIED"

// Why codes (Gap.Code).
const (
	GapPermitFactsUnavailable    = "PERMIT_FACTS_NOT_CONFIGURED"
	GapPermitNotFound            = "PERMIT_NOT_FOUND"
	GapPermitExpiryMissing       = "PERMIT_EXPIRY_MISSING"
	GapPermitExpiryInvalid       = "PERMIT_EXPIRY_INVALID"
	GapPermitProvisional         = "PERMIT_STATUS_PROVISIONAL"
	GapPermitStatusNotEvaluable  = "PERMIT_STATUS_NOT_EVALUABLE"
	GapPermitEntityMismatch      = "PERMIT_ENTITY_MISMATCH"
	GapApplicabilityMissing      = "APPLICABILITY_DECISION_MISSING"
	GapApplicabilityNotFound     = "APPLICABILITY_DECISION_NOT_FOUND"
	GapApplicabilityNotApplic    = "APPLICABILITY_NOT_APPLICABLE"
	GapApplicabilityUncertain    = "APPLICABILITY_UNCERTAIN"
	GapApplicabilityReview       = "APPLICABILITY_REVIEW_PENDING"
	GapApplicabilityNotEffect    = "APPLICABILITY_NOT_EFFECTIVE"
	GapApplicabilityMismatch     = "APPLICABILITY_SCOPE_MISMATCH"
	GapApplicabilityNoRuleRef    = "APPLICABILITY_RULE_REF_MISSING"
	GapResolverNotConfigured     = "RULE_RESOLVER_NOT_CONFIGURED"
	GapNoCertifiedRule           = "NO_CERTIFIED_RULE"
	GapJurisdictionUnsupported   = "JURISDICTION_NOT_SUPPORTED"
	GapPackNotCertified          = "PACK_NOT_CERTIFIED"
	GapRuleAmbiguous             = "RULE_AMBIGUOUS"
	GapRuleFactsRefused          = "RULE_FACTS_REFUSED"
	GapRuleFieldMissing          = "RULE_FIELD_MISSING"
	GapRuleFieldInvalid          = "RULE_FIELD_INVALID"
	GapRuleNotEffective          = "RULE_NOT_YET_EFFECTIVE"
	GapRuleJurisdictionMismatch  = "RULE_JURISDICTION_MISMATCH"
	GapAnchorUnsupported         = "RULE_ANCHOR_UNSUPPORTED"
	GapAnchorPrecision           = "ANCHOR_PRECISION_UNAVAILABLE"
	GapCalendarNotConfigured     = "CALENDAR_NOT_CONFIGURED"
	GapCalendarNotFound          = "CALENDAR_NOT_FOUND"
	GapCalendarNotPublished      = "CALENDAR_NOT_PUBLISHED"
	GapCalendarMismatch          = "CALENDAR_MISMATCH"
	GapCalendarInvalid           = "CALENDAR_INVALID"
	GapRuleSchemaUnsupported     = "RULE_SCHEMA_UNSUPPORTED"
	GapRuleConventionUnsupported = "RULE_CONVENTION_UNSUPPORTED"
	GapUpstreamDueMismatch       = "UPSTREAM_DUE_DATE_MISMATCH"
	GapNoBusinessDay             = "NO_BUSINESS_DAY_FOUND"
	GapDependencyDown            = "RULES_DEPENDENCY_UNAVAILABLE"
)

// Gap is one reason an evaluation is not certified.
type Gap struct {
	Result string `json:"result"` // the result this reason alone would produce
	Code   string `json:"code"`
	Field  string `json:"field,omitempty"`
	Detail string `json:"detail"`
}

func gapRank(result string) int {
	switch result {
	case DeadlineBlocked:
		return 3
	case DeadlineNotConfigured:
		return 2
	case DeadlineNotChecked:
		return 1
	}
	return 0
}

// ActionRequired is the assigned action raised when no certified deadline exists. It is recorded on the evaluation
// and announced by an outbox event; a consumer (workflow, notification) owns the assignment itself.
type ActionRequired struct {
	ActionType string `json:"action_type"`
	// Assignee names a role to route to, never a person: it is resolved downstream from the entity's owners.
	Assignee string   `json:"assignee"`
	Summary  string   `json:"summary"`
	Codes    []string `json:"reason_codes"`
}

const (
	AssigneeLegalOps = "LEGAL_OPERATIONS"
	AssigneeRegister = "PERMIT_REGISTER_OWNER"
	AssigneeRules    = "JURISDICTION_RULES_OWNER"
)

func actionFor(gaps []Gap) *ActionRequired {
	if len(gaps) == 0 {
		return nil
	}
	top := gaps[0]
	a := &ActionRequired{Codes: make([]string, 0, len(gaps))}
	for _, g := range gaps {
		a.Codes = append(a.Codes, g.Code)
	}
	switch top.Code {
	case GapPermitFactsUnavailable, GapPermitNotFound, GapPermitExpiryMissing, GapPermitExpiryInvalid, GapPermitProvisional,
		GapPermitStatusNotEvaluable, GapPermitEntityMismatch:
		a.ActionType, a.Assignee = "VERIFY_PERMIT_FACTS", AssigneeRegister
		a.Summary = "Confirm the permit's status and expiry in the permits register with authority evidence, then re-evaluate."
	case GapApplicabilityMissing, GapApplicabilityNotFound, GapApplicabilityNotApplic, GapApplicabilityUncertain, GapApplicabilityReview,
		GapApplicabilityNotEffect, GapApplicabilityMismatch, GapApplicabilityNoRuleRef:
		a.ActionType, a.Assignee = "RESOLVE_APPLICABILITY", AssigneeLegalOps
		a.Summary = "Record or review an APPLICABLE applicability decision naming the licence rule, then re-evaluate."
	case GapNoCertifiedRule, GapJurisdictionUnsupported, GapPackNotCertified:
		a.ActionType, a.Assignee = "AWAIT_CERTIFIED_RULE_PACK", AssigneeRules
		a.Summary = "No certified rule pack covers this licence yet. The deadline has NOT been checked; obtain a certified pack or manage it manually."
	case GapRuleAmbiguous, GapRuleFactsRefused, GapRuleJurisdictionMismatch, GapUpstreamDueMismatch:
		a.ActionType, a.Assignee = "RESOLVE_RULE_AMBIGUITY", AssigneeRules
		a.Summary = "The rule pack answer is ambiguous or contradicts the facts; the rules owner must resolve it."
	default:
		a.ActionType, a.Assignee = "CONFIGURE_LICENCE_DEADLINE_RULE", AssigneeRules
		a.Summary = "The certified rule resolution or calendar is incomplete; complete the rule pack or calendar, then re-evaluate."
	}
	return a
}

// ── inputs ───────────────────────────────────────────────────────────────────

// PermitFacts are the authoritative LEG-10 facts of one permit, as the permits register holds them.
type PermitFacts struct {
	PermitID      string `json:"permit_id"`
	PermitVersion int    `json:"permit_version"`
	LegalEntityID string `json:"legal_entity_id"`
	Jurisdiction  string `json:"jurisdiction_code"`
	PermitType    string `json:"permit_type,omitempty"`
	Status        string `json:"status"`
	ExpiryDate    string `json:"expiry_date,omitempty"` // YYYY-MM-DD
	// ExpiryBasis is AUTHORITY_EVIDENCE or DATE_ONLY (a date reading with no authority evidence behind it).
	ExpiryBasis string `json:"expiry_basis,omitempty"`
}

// ApplicabilityFacts are the parts of an applicability decision the engine reads.
type ApplicabilityFacts struct {
	ApplicabilityDecisionID string     `json:"applicability_decision_id"`
	Decision                string     `json:"decision"`
	JurisdictionCode        string     `json:"jurisdiction_code"`
	EntityRef               string     `json:"entity_ref"`
	SourceRuleRef           string     `json:"source_rule_ref"`
	SourceRuleVersion       string     `json:"source_rule_version"`
	EffectiveFrom           time.Time  `json:"effective_from"`
	EffectiveTo             *time.Time `json:"effective_to,omitempty"`
	ReviewRequired          bool       `json:"review_required"`
}

// Resolution statuses a rule resolver answers with (an outage is an error, not a status).
const (
	ResolutionResolved        = "RESOLVED"
	ResolutionNoRule          = "NO_RULE"
	ResolutionUnsupported     = "UNSUPPORTED_JURISDICTION"
	ResolutionPackNotCertfied = "PACK_NOT_CERTIFIED"
	ResolutionAmbiguous       = "AMBIGUOUS"
	ResolutionNoCalendar      = "NO_CALENDAR"
	ResolutionInvalidFacts    = "INVALID_FACTS"
	// ResolutionNotConfigured: a rule is in force but the rule service says it does not state every member (see MissingFields).
	ResolutionNotConfigured = "NOT_CONFIGURED"
	// ResolutionUnsupportedSchema: the rule in force is a legacy (schema v1) rule, which carries no BEFORE/AFTER direction.
	ResolutionUnsupportedSchema = "UNSUPPORTED_SCHEMA"
)

// Offset directions and units of a licence deadline rule.
const (
	DirectionBefore = "BEFORE"
	DirectionAfter  = "AFTER"

	UnitDays   = "DAYS"
	UnitWeeks  = "WEEKS"
	UnitMonths = "MONTHS"
	UnitYears  = "YEARS"
	// UnitBusinessDays is a rule unit this engine does not count; a rule in it is refused, never approximated.
	UnitBusinessDays = "BUSINESS_DAY"

	InclusionExclusive = "EXCLUSIVE"
	MonthEndClamp      = "CLAMP_TO_LAST_DAY"

	ConventionNone     = "NONE"
	ConventionNext     = "NEXT"
	ConventionPrevious = "PREVIOUS"

	AnchorPermitExpiry = "PERMIT_EXPIRY"
	PrecisionDate      = "DATE"
	PrecisionDateTime  = "DATETIME"
)

// RuleResolution is the certified rule resolution a deadline needs (Q8). The rule pack is its only source. Every
// field is explicit: a zero value means "the pack did not say", and the evaluation then stays NOT_CONFIGURED.
type RuleResolution struct {
	Status       string `json:"status"`
	DecisionID   string `json:"decision_id,omitempty"` // jurisdiction-rules-svc decision record
	Jurisdiction string `json:"jurisdiction_code,omitempty"`
	Regime       string `json:"regime,omitempty"`

	RuleID      string `json:"rule_id,omitempty"`
	RuleVersion string `json:"rule_version,omitempty"`
	RuleHash    string `json:"rule_hash,omitempty"` // content digest of the released rule
	PackRef     string `json:"pack_ref,omitempty"`
	PackVersion string `json:"pack_version,omitempty"`

	AnchorKind      string `json:"anchor_kind,omitempty"`
	AnchorPrecision string `json:"anchor_precision,omitempty"`

	Direction  string `json:"direction,omitempty"`
	Magnitude  *int   `json:"magnitude,omitempty"`
	Unit       string `json:"unit,omitempty"`
	Convention string `json:"business_day_convention,omitempty"`
	// Inclusion and MonthEnd are the rule's counting conventions. This engine counts EXCLUSIVE periods and clamps a month-end
	// overflow to the last day, so any other value is refused (NOT_CONFIGURED), never approximated.
	Inclusion string `json:"inclusion,omitempty"`
	MonthEnd  string `json:"month_end_behaviour,omitempty"`

	CalendarCode    string `json:"calendar_code,omitempty"`
	CalendarVersion int    `json:"calendar_version,omitempty"`
	CalendarDigest  string `json:"calendar_digest,omitempty"` // content digest of the calendar version the rule pinned
	Timezone        string `json:"timezone,omitempty"`
	CutoffTime      string `json:"cutoff_time,omitempty"` // HH:MM authority-local

	EffectiveDate  string `json:"effective_date,omitempty"`
	SourceCitation string `json:"source_citation,omitempty"`
	Approver       string `json:"approver,omitempty"`
	ApprovedAt     string `json:"approved_at,omitempty"` // when the approver approved the rule (informational)

	// MissingFields are the members the rule service says the rule in force does not state (status NOT_CONFIGURED).
	MissingFields []string `json:"missing_fields,omitempty"`

	// UpstreamDueDate is optional: when the pack also states a due date it must equal the engine's (a cross-check only).
	UpstreamDueDate string `json:"upstream_due_date,omitempty"`
	Detail          string `json:"detail,omitempty"`
}

// CalendarVersion is a REF-10 calendar version, as published.
type CalendarVersion struct {
	CalendarCode  string   `json:"calendar_code"`
	Version       int      `json:"version"`
	Status        string   `json:"status"`
	Timezone      string   `json:"timezone"`
	WeekendDays   []int    `json:"weekend_days"`
	CutoffTime    string   `json:"cutoff_time,omitempty"`
	Holidays      []string `json:"holidays"` // observed dates, YYYY-MM-DD
	ContentDigest string   `json:"content_digest,omitempty"`
}

// ── outputs ──────────────────────────────────────────────────────────────────

// DeadlineAdjustment is one step between the base date and the final due date.
type DeadlineAdjustment struct {
	Kind   string `json:"kind"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// DeadlineReceipt is the calculation receipt: everything needed to replay the answer.
type DeadlineReceipt struct {
	Engine        string               `json:"engine"`
	AnchorKind    string               `json:"anchor_kind"`
	AnchorDate    string               `json:"anchor_date"`
	AnchorSource  string               `json:"anchor_source"`
	AnchorPrec    string               `json:"anchor_precision"`
	Direction     string               `json:"direction"`
	Magnitude     int                  `json:"magnitude"`
	Unit          string               `json:"unit"`
	BaseDate      string               `json:"base_date"`
	Convention    string               `json:"business_day_convention"`
	Adjustments   []DeadlineAdjustment `json:"adjustments"`
	FinalDate     string               `json:"final_local_date"`
	CutoffTime    string               `json:"cutoff_time"`
	Timezone      string               `json:"timezone"`
	DueInstantUTC string               `json:"due_instant_utc"`
	CalendarCode  string               `json:"calendar_code"`
	CalendarVer   int                  `json:"calendar_version"`
	CalendarHash  string               `json:"calendar_content_digest,omitempty"`
	RuleID        string               `json:"rule_id"`
	RuleVersion   string               `json:"rule_version"`
	RuleHash      string               `json:"rule_hash"`
	PackRef       string               `json:"pack_ref"`
	PackVersion   string               `json:"pack_version"`
	Steps         []string             `json:"steps"`
}

// DeadlineEngineVersion names the arithmetic; it is part of every receipt.
const DeadlineEngineVersion = "licence-deadline/1"

// DeadlineOutcome is what the engine concludes. It holds no clock fields unless Result is CERTIFIED.
type DeadlineOutcome struct {
	Result         string
	Reasons        []Gap
	Action         *ActionRequired
	Resolution     *RuleResolution
	ResolutionHash string
	AnchorDate     string
	AnchorSource   string
	BaseDate       string
	Adjustments    []DeadlineAdjustment
	DueInstant     *time.Time
	Receipt        *DeadlineReceipt
	ReceiptHash    string
	// ContentHash fingerprints the conclusion: the same facts, rule and calendar always give the same hash.
	ContentHash string
}

// DeadlineInputs is everything the engine may read. Now is the evaluation instant (server clock, never the caller's).
type DeadlineInputs struct {
	Now        time.Time
	Permit     *PermitFacts
	Decision   *ApplicabilityFacts
	Resolution *RuleResolution
	Calendar   *CalendarVersion
	// Pre are gaps found while gathering inputs (connector not configured, a record not found).
	Pre []Gap
}

var jurisdictionCodePattern = regexp.MustCompile(`^[A-Z]{2}(-[A-Z0-9]{1,3})?$`)

// JurisdictionCodeSyntaxValid reports whether s looks like an ISO 3166-1 alpha-2 country or ISO 3166-2 subdivision
// code. A false answer is a malformed identifier (HTTP 422), which is different from a well-formed code nobody
// certifies a pack for (NOT_CHECKED) and from the rules service being down (503).
func JurisdictionCodeSyntaxValid(s string) bool { return jurisdictionCodePattern.MatchString(s) }

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// HashJSON returns a stable digest of v's JSON form (struct field order is fixed, so it is deterministic).
func HashJSON(v any) string {
	b, _ := json.Marshal(v)
	return sha(b)
}

// PreflightDeadline checks the facts available before the rule pack is asked. It returns the gaps (sorted worst
// first); an empty list means the rule resolver may be called.
func PreflightDeadline(now time.Time, p *PermitFacts, d *ApplicabilityFacts, pre []Gap) []Gap {
	gaps := append([]Gap(nil), pre...)
	add := func(result, code, field, detail string) {
		gaps = append(gaps, Gap{Result: result, Code: code, Field: field, Detail: detail})
	}
	if p != nil {
		switch {
		case p.Status == "APPLIED" || p.Status == "PENDING":
			add(DeadlineNotChecked, GapPermitProvisional, "status", "the permit is "+p.Status+" in the register; a provisional permit has no certified expiry")
		case p.Status == "EXPIRED" && p.ExpiryBasis != "AUTHORITY_EVIDENCE":
			add(DeadlineNotChecked, GapPermitProvisional, "expiry_basis", "the permit reads EXPIRED from the date alone, without authority evidence")
		case p.Status != "ACTIVE" && p.Status != "EXPIRED":
			add(DeadlineBlocked, GapPermitStatusNotEvaluable, "status", "a permit that is "+p.Status+" has no renewal deadline to evaluate")
		}
		switch {
		case strings.TrimSpace(p.ExpiryDate) == "":
			add(DeadlineNotConfigured, GapPermitExpiryMissing, "expiry_date", "the permits register holds no expiry date for this permit")
		case !validDay(p.ExpiryDate):
			add(DeadlineBlocked, GapPermitExpiryInvalid, "expiry_date", "the register's expiry date is not YYYY-MM-DD")
		}
		if strings.TrimSpace(p.Jurisdiction) == "" {
			add(DeadlineNotConfigured, GapRuleFieldMissing, "jurisdiction_code", "the permit names no jurisdiction")
		}
	}
	if d != nil && p != nil {
		switch {
		case d.Decision == "NOT_APPLICABLE":
			add(DeadlineBlocked, GapApplicabilityNotApplic, "decision", "the applicability decision says this obligation does not apply")
		case d.Decision == "UNCERTAIN":
			add(DeadlineBlocked, GapApplicabilityUncertain, "decision", "the applicability decision is UNCERTAIN")
		case d.Decision != "APPLICABLE":
			add(DeadlineBlocked, GapApplicabilityUncertain, "decision", "the applicability decision is not APPLICABLE")
		}
		if d.ReviewRequired {
			add(DeadlineNotChecked, GapApplicabilityReview, "review_required", "the applicability decision is awaiting review")
		}
		if now.Before(d.EffectiveFrom) || (d.EffectiveTo != nil && !now.Before(*d.EffectiveTo)) {
			add(DeadlineNotChecked, GapApplicabilityNotEffect, "effective_from", "the applicability decision is not in effect now")
		}
		if d.EntityRef != "" && d.EntityRef != p.LegalEntityID {
			add(DeadlineBlocked, GapApplicabilityMismatch, "entity_ref", "the applicability decision is for a different legal entity than the permit")
		}
		if d.JurisdictionCode != "" && p.Jurisdiction != "" && !strings.EqualFold(d.JurisdictionCode, p.Jurisdiction) {
			add(DeadlineBlocked, GapApplicabilityMismatch, "jurisdiction_code", "the applicability decision is for a different jurisdiction than the permit")
		}
		if strings.TrimSpace(d.SourceRuleRef) == "" {
			add(DeadlineNotConfigured, GapApplicabilityNoRuleRef, "source_rule_ref", "the applicability decision names no source rule")
		}
	}
	sortGaps(gaps)
	return gaps
}

func sortGaps(g []Gap) {
	sort.SliceStable(g, func(i, j int) bool {
		if gapRank(g[i].Result) != gapRank(g[j].Result) {
			return gapRank(g[i].Result) > gapRank(g[j].Result)
		}
		if g[i].Code != g[j].Code {
			return g[i].Code < g[j].Code
		}
		return g[i].Field < g[j].Field
	})
}

func finish(out *DeadlineOutcome, in DeadlineInputs, gaps []Gap) *DeadlineOutcome {
	sortGaps(gaps)
	out.Reasons = gaps
	if len(gaps) > 0 {
		out.Result = gaps[0].Result
		out.Action = actionFor(gaps)
		out.DueInstant, out.Receipt, out.BaseDate, out.ReceiptHash, out.Adjustments = nil, nil, "", "", nil
	} else {
		out.Result = DeadlineCertified
	}
	if out.Reasons == nil {
		out.Reasons = []Gap{}
	}
	type fp struct {
		Result     string
		Reasons    []Gap
		PermitID   string
		PermitVer  int
		Expiry     string
		Status     string
		Decision   string
		Resolution string
		Due        string
	}
	f := fp{Result: out.Result, Reasons: out.Reasons, Resolution: out.ResolutionHash}
	if in.Permit != nil {
		f.PermitID, f.PermitVer, f.Expiry, f.Status = in.Permit.PermitID, in.Permit.PermitVersion, in.Permit.ExpiryDate, in.Permit.Status
	}
	if in.Decision != nil {
		f.Decision = in.Decision.ApplicabilityDecisionID
	}
	if out.DueInstant != nil {
		f.Due = out.DueInstant.UTC().Format(time.RFC3339)
	}
	out.ContentHash = HashJSON(f)
	return out
}

// EvaluateLicenceDeadline concludes an evaluation. It is a pure function of its inputs.
func EvaluateLicenceDeadline(in DeadlineInputs) *DeadlineOutcome {
	out := &DeadlineOutcome{}
	gaps := PreflightDeadline(in.Now, in.Permit, in.Decision, in.Pre)
	if len(gaps) > 0 || in.Permit == nil || in.Decision == nil {
		if in.Permit == nil && len(gaps) == 0 {
			gaps = append(gaps, Gap{Result: DeadlineNotConfigured, Code: GapPermitFactsUnavailable, Detail: "no permit facts were available"})
		}
		if in.Decision == nil && len(gaps) == 0 {
			gaps = append(gaps, Gap{Result: DeadlineNotConfigured, Code: GapApplicabilityMissing, Detail: "no applicability decision was available"})
		}
		return finish(out, in, gaps)
	}
	r := in.Resolution
	if r == nil {
		return finish(out, in, []Gap{{Result: DeadlineNotConfigured, Code: GapResolverNotConfigured, Detail: "no rule resolution was obtained"}})
	}
	out.Resolution = r
	out.ResolutionHash = HashJSON(r)
	switch r.Status {
	case ResolutionResolved, ResolutionNotConfigured:
	case ResolutionUnsupportedSchema:
		return finish(out, in, []Gap{{Result: DeadlineNotChecked, Code: GapRuleSchemaUnsupported, Detail: orDefault(r.Detail, "the rule in force is a legacy (schema v1) rule with no BEFORE/AFTER direction")}})
	case ResolutionNoRule:
		return finish(out, in, []Gap{{Result: DeadlineNotChecked, Code: GapNoCertifiedRule, Detail: orDefault(r.Detail, "the rule pack holds no certified rule for this licence")}})
	case ResolutionUnsupported:
		return finish(out, in, []Gap{{Result: DeadlineNotChecked, Code: GapJurisdictionUnsupported, Detail: orDefault(r.Detail, "no certified pack supports this jurisdiction")}})
	case ResolutionPackNotCertfied:
		return finish(out, in, []Gap{{Result: DeadlineNotChecked, Code: GapPackNotCertified, Detail: orDefault(r.Detail, "the pack the rule comes from is not verified/certified")}})
	case ResolutionAmbiguous:
		return finish(out, in, []Gap{{Result: DeadlineBlocked, Code: GapRuleAmbiguous, Detail: orDefault(r.Detail, "the rule pack answered ambiguously")}})
	case ResolutionNoCalendar:
		return finish(out, in, []Gap{{Result: DeadlineNotConfigured, Code: GapCalendarNotConfigured, Detail: orDefault(r.Detail, "the rule names no usable calendar")}})
	case ResolutionInvalidFacts:
		return finish(out, in, []Gap{{Result: DeadlineBlocked, Code: GapRuleFactsRefused, Detail: orDefault(r.Detail, "the rule pack refused the facts")}})
	default:
		return finish(out, in, []Gap{{Result: DeadlineNotConfigured, Code: GapResolverNotConfigured, Detail: "unknown resolution status " + r.Status}})
	}

	var gaps2 []Gap
	miss := func(field, what string) {
		gaps2 = append(gaps2, Gap{Result: DeadlineNotConfigured, Code: GapRuleFieldMissing, Field: field, Detail: "the rule resolution does not state " + what})
	}
	bad := func(result, code, field, detail string) {
		gaps2 = append(gaps2, Gap{Result: result, Code: code, Field: field, Detail: detail})
	}
	for _, f := range []struct{ v, name, what string }{
		{r.RuleID, "rule_id", "the rule id"}, {r.RuleVersion, "rule_version", "the rule version"}, {r.RuleHash, "rule_hash", "the rule content hash"},
		{r.PackRef, "pack_ref", "the released rule pack"}, {r.PackVersion, "pack_version", "the released rule pack version"},
		{r.Regime, "regime", "the regime"}, {r.Inclusion, "inclusion", "the inclusion convention"}, {r.MonthEnd, "month_end_behaviour", "the month-end behaviour"},
		{r.CalendarDigest, "calendar_digest", "the pinned calendar's content digest"},
		{r.Jurisdiction, "jurisdiction_code", "the jurisdiction"}, {r.AnchorKind, "anchor_kind", "which fact the clock counts from"},
		{r.AnchorPrecision, "anchor_precision", "the anchor precision"}, {r.Direction, "direction", "the offset direction (BEFORE/AFTER)"},
		{r.Unit, "unit", "the offset unit"}, {r.Convention, "business_day_convention", "the business-day convention"},
		{r.CalendarCode, "calendar_code", "the calendar"}, {r.Timezone, "timezone", "the IANA time zone"}, {r.CutoffTime, "cutoff_time", "the cutoff time"},
		{r.EffectiveDate, "effective_date", "the rule's effective date"}, {r.SourceCitation, "source_citation", "the source citation"},
		{r.Approver, "approver", "the approver"},
	} {
		if strings.TrimSpace(f.v) == "" {
			miss(f.name, f.what)
		}
	}
	if r.Magnitude == nil {
		miss("magnitude", "the offset magnitude")
	} else if *r.Magnitude < 0 || *r.Magnitude > 3660 {
		bad(DeadlineBlocked, GapRuleFieldInvalid, "magnitude", "the offset magnitude is outside 0..3660")
	}
	if r.CalendarVersion <= 0 {
		miss("calendar_version", "the calendar version")
	}
	if r.Direction != "" && r.Direction != DirectionBefore && r.Direction != DirectionAfter {
		bad(DeadlineBlocked, GapRuleFieldInvalid, "direction", "direction must be BEFORE or AFTER")
	}
	switch r.Unit {
	case "", UnitDays, UnitWeeks, UnitMonths, UnitYears:
	case UnitBusinessDays:
		bad(DeadlineNotConfigured, GapRuleConventionUnsupported, "unit", "this engine does not count business days; the rule is stated in "+UnitBusinessDays)
	default:
		bad(DeadlineBlocked, GapRuleFieldInvalid, "unit", "unit must be DAYS, WEEKS, MONTHS or YEARS")
	}
	switch r.Convention {
	case "", ConventionNone, ConventionNext, ConventionPrevious:
	default:
		bad(DeadlineBlocked, GapRuleFieldInvalid, "business_day_convention", "business_day_convention must be NONE, NEXT or PREVIOUS")
	}
	if r.Inclusion != "" && r.Inclusion != InclusionExclusive {
		bad(DeadlineNotConfigured, GapRuleConventionUnsupported, "inclusion", "this engine counts EXCLUSIVE periods only; the rule is "+r.Inclusion)
	}
	if r.MonthEnd != "" && r.MonthEnd != MonthEndClamp {
		bad(DeadlineNotConfigured, GapRuleConventionUnsupported, "month_end_behaviour", "this engine clamps a month-end overflow to the last day; the rule is "+r.MonthEnd)
	}
	if r.AnchorKind != "" && r.AnchorKind != AnchorPermitExpiry {
		bad(DeadlineNotConfigured, GapAnchorUnsupported, "anchor_kind", "this evaluation counts only from "+AnchorPermitExpiry)
	}
	if r.AnchorPrecision != "" && r.AnchorPrecision != PrecisionDate {
		bad(DeadlineNotConfigured, GapAnchorPrecision, "anchor_precision", "the permits register holds the expiry as a date; the rule asks for "+r.AnchorPrecision)
	}
	if r.CutoffTime != "" {
		if _, _, ok := parseHHMM(r.CutoffTime); !ok {
			bad(DeadlineBlocked, GapRuleFieldInvalid, "cutoff_time", "cutoff_time must be HH:MM")
		}
	}
	var loc *time.Location
	if r.Timezone != "" {
		l, err := time.LoadLocation(r.Timezone)
		if err != nil || strings.EqualFold(r.Timezone, "Local") {
			bad(DeadlineBlocked, GapRuleFieldInvalid, "timezone", "timezone is not an IANA zone")
		} else {
			loc = l
		}
	}
	if r.EffectiveDate != "" {
		switch {
		case !validDay(r.EffectiveDate):
			bad(DeadlineBlocked, GapRuleFieldInvalid, "effective_date", "effective_date must be YYYY-MM-DD")
		case r.EffectiveDate > in.Now.UTC().Format(licenceDayLayout):
			bad(DeadlineNotChecked, GapRuleNotEffective, "effective_date", "the rule takes effect on "+r.EffectiveDate)
		}
	}
	if r.Jurisdiction != "" && !strings.EqualFold(r.Jurisdiction, in.Permit.Jurisdiction) {
		bad(DeadlineBlocked, GapRuleJurisdictionMismatch, "jurisdiction_code", "the rule is for "+r.Jurisdiction+", the permit is in "+in.Permit.Jurisdiction)
	}

	cal := in.Calendar
	switch {
	case cal == nil:
		if r.CalendarCode != "" && r.CalendarVersion > 0 {
			bad(DeadlineNotConfigured, GapCalendarNotFound, "calendar", "the calendar version the rule names was not found")
		}
	default:
		if r.CalendarCode != "" && r.CalendarVersion > 0 && (cal.CalendarCode != r.CalendarCode || cal.Version != r.CalendarVersion) {
			bad(DeadlineBlocked, GapCalendarMismatch, "calendar", "the calendar read is not the version the rule names")
		}
		if cal.Status != "PUBLISHED" {
			bad(DeadlineNotChecked, GapCalendarNotPublished, "calendar", "the calendar version is "+cal.Status+", not PUBLISHED")
		}
		if r.CalendarDigest != "" && cal.ContentDigest != r.CalendarDigest {
			bad(DeadlineBlocked, GapCalendarMismatch, "calendar_digest", "the calendar read does not have the content digest the rule resolution pinned")
		}
		if r.Timezone != "" && cal.Timezone != "" && r.Timezone != cal.Timezone {
			bad(DeadlineBlocked, GapCalendarMismatch, "timezone", "the rule's time zone differs from the calendar's")
		}
		if len(cal.WeekendDays) == 0 {
			bad(DeadlineNotConfigured, GapCalendarInvalid, "weekend_days", "the calendar states no weekend days")
		}
	}
	if r.Status == ResolutionNotConfigured {
		seen := map[string]bool{}
		for _, g := range gaps2 {
			seen[g.Field] = true
		}
		for _, f := range r.MissingFields {
			if !seen[f] {
				seen[f] = true
				miss(f, "'"+f+"'")
			}
		}
		if len(gaps2) == 0 {
			gaps2 = append(gaps2, Gap{Result: DeadlineNotConfigured, Code: GapRuleFieldMissing, Detail: orDefault(r.Detail, "the rule service reports the rule in force as NOT_CONFIGURED")})
		}
	}
	if len(gaps2) > 0 {
		return finish(out, in, gaps2)
	}

	// ── arithmetic ──
	anchor, _ := parseDay(in.Permit.ExpiryDate)
	mag := *r.Magnitude
	sign := 1
	if r.Direction == DirectionBefore {
		sign = -1
	}
	rc := &DeadlineReceipt{Engine: DeadlineEngineVersion, AnchorKind: r.AnchorKind, AnchorDate: in.Permit.ExpiryDate, AnchorPrec: PrecisionDate,
		AnchorSource: fmt.Sprintf("LEG-10 permit %s v%d expires_on", in.Permit.PermitID, in.Permit.PermitVersion),
		Direction:    r.Direction, Magnitude: mag, Unit: r.Unit, Convention: r.Convention, CutoffTime: r.CutoffTime, Timezone: r.Timezone,
		CalendarCode: cal.CalendarCode, CalendarVer: cal.Version, CalendarHash: cal.ContentDigest, RuleID: r.RuleID, RuleVersion: r.RuleVersion,
		RuleHash: r.RuleHash, PackRef: r.PackRef, PackVersion: r.PackVersion, Adjustments: []DeadlineAdjustment{}}
	step := func(f string, a ...any) { rc.Steps = append(rc.Steps, fmt.Sprintf(f, a...)) }
	step("anchor %s = %s (%s)", r.AnchorKind, rc.AnchorDate, rc.AnchorSource)
	base := shiftDate(anchor, sign*mag, r.Unit)
	rc.BaseDate = base.Format(licenceDayLayout)
	step("%s %d %s = %s", strings.ToLower(r.Direction), mag, r.Unit, rc.BaseDate)

	holidays := map[string]bool{}
	for _, h := range cal.Holidays {
		holidays[h] = true
	}
	weekend := map[int]bool{}
	for _, w := range cal.WeekendDays {
		weekend[w] = true
	}
	final := base
	if r.Convention != ConventionNone {
		dir := 1
		if r.Convention == ConventionPrevious {
			dir = -1
		}
		found := false
		for i := 0; i < 366; i++ {
			day := final.Format(licenceDayLayout)
			switch {
			case weekend[int(final.Weekday())]:
				step("%s is a weekend day", day)
			case holidays[day]:
				step("%s is a holiday", day)
			default:
				found = true
			}
			if found {
				break
			}
			next := final.AddDate(0, 0, dir)
			rc.Adjustments = append(rc.Adjustments, DeadlineAdjustment{Kind: "BUSINESS_DAY_" + r.Convention, From: day, To: next.Format(licenceDayLayout),
				Reason: "not a business day in calendar " + cal.CalendarCode})
			final = next
		}
		if !found {
			return finish(out, in, []Gap{{Result: DeadlineBlocked, Code: GapNoBusinessDay, Detail: "no business day within a year in the calendar"}})
		}
	}
	rc.FinalDate = final.Format(licenceDayLayout)
	if r.UpstreamDueDate != "" && r.UpstreamDueDate != rc.FinalDate {
		return finish(out, in, []Gap{{Result: DeadlineBlocked, Code: GapUpstreamDueMismatch, Detail: "the rule pack states due date " + r.UpstreamDueDate + " but the engine derives " + rc.FinalDate}})
	}
	hh, mm, _ := parseHHMM(r.CutoffTime)
	due := time.Date(final.Year(), final.Month(), final.Day(), hh, mm, 0, 0, loc).UTC()
	rc.DueInstantUTC = due.Format(time.RFC3339)
	step("cutoff %s %s on %s = %s", r.CutoffTime, r.Timezone, rc.FinalDate, rc.DueInstantUTC)

	out.AnchorDate, out.AnchorSource = rc.AnchorDate, rc.AnchorSource
	out.BaseDate, out.Adjustments, out.DueInstant, out.Receipt = rc.BaseDate, rc.Adjustments, &due, rc
	out.ReceiptHash = HashJSON(rc)
	return finish(out, in, nil)
}

func orDefault(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return s
}

func parseHHMM(s string) (int, int, bool) {
	var h, m int
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(s, "%02d:%02d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

// shiftDate moves d by n units; months and years keep the day of month, clamped to the end of a shorter month.
func shiftDate(d time.Time, n int, unit string) time.Time {
	switch unit {
	case UnitDays:
		return d.AddDate(0, 0, n)
	case UnitWeeks:
		return d.AddDate(0, 0, 7*n)
	}
	months := n
	if unit == UnitYears {
		months = 12 * n
	}
	y, m, day := d.Date()
	first := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, months, 0)
	last := time.Date(first.Year(), first.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day, 0, 0, 0, 0, time.UTC)
}

// ── persisted record ─────────────────────────────────────────────────────────

// Evaluation triggers detected by the server (never taken on trust from the caller).
const (
	ChangeInitial         = "INITIAL"
	ChangePermitStatus    = "PERMIT_STATUS_CHANGED"
	ChangePermitExpiry    = "PERMIT_EXPIRY_CHANGED"
	ChangePermitVersion   = "PERMIT_VERSION_CHANGED"
	ChangeRuleVersion     = "RULE_VERSION_CHANGED"
	ChangeApplicability   = "APPLICABILITY_CHANGED"
	ChangeCalendarVersion = "CALENDAR_VERSION_CHANGED"
	ChangeResultChanged   = "RESULT_CHANGED"
)

// LicenceDeadlineEvaluation is one stored evaluation. Successors link to their predecessor; none is ever updated.
type LicenceDeadlineEvaluation struct {
	EvaluationID            string               `json:"evaluation_id"`
	TenantID                string               `json:"tenant_id"`
	LegalEntityID           string               `json:"legal_entity_id"`
	PermitID                string               `json:"permit_id"`
	PermitVersion           *int                 `json:"permit_version,omitempty"`
	PermitStatus            *string              `json:"permit_status,omitempty"`
	PermitExpiryDate        *string              `json:"permit_expiry_date,omitempty"`
	JurisdictionCode        *string              `json:"jurisdiction_code,omitempty"`
	ApplicabilityDecisionID *string              `json:"applicability_decision_id,omitempty"`
	Sequence                int                  `json:"sequence"`
	PredecessorID           *string              `json:"predecessor_evaluation_id,omitempty"`
	ChangeReasons           []string             `json:"change_reasons"`
	Note                    string               `json:"note,omitempty"`
	Result                  string               `json:"result"`
	Certified               bool                 `json:"certified"`
	Preview                 bool                 `json:"preview"`
	Warnings                []string             `json:"warnings,omitempty"`
	Reasons                 []Gap                `json:"reasons"`
	ActionRequired          *ActionRequired      `json:"action_required,omitempty"`
	Resolution              *RuleResolution      `json:"rule_resolution,omitempty"`
	ResolutionHash          *string              `json:"resolution_hash,omitempty"`
	RuleHash                *string              `json:"rule_hash,omitempty"`
	AnchorDate              *string              `json:"anchor_date,omitempty"`
	AnchorSource            *string              `json:"anchor_source,omitempty"`
	BaseDate                *string              `json:"base_date,omitempty"`
	Adjustments             []DeadlineAdjustment `json:"adjustments"`
	DueInstant              *time.Time           `json:"due_instant,omitempty"`
	CalculationReceipt      *DeadlineReceipt     `json:"calculation_receipt,omitempty"`
	ReceiptHash             *string              `json:"receipt_hash,omitempty"`
	ContentHash             string               `json:"content_hash"`
	AsOf                    time.Time            `json:"as_of"`
	IdempotencyKey          string               `json:"idempotency_key,omitempty"`
	CorrelationID           string               `json:"correlation_id,omitempty"`
	CreatedBy               string               `json:"created_by,omitempty"`
	CreatedAt               time.Time            `json:"created_at"`
	// Unchanged is true when a re-evaluation found nothing different and returned the head instead of a successor.
	Unchanged bool `json:"unchanged,omitempty"`
}

// RecordDeadlineParams is one evaluation to append.
type RecordDeadlineParams struct {
	LegalEntityID   string
	PermitID        string
	DecisionID      string
	ExpectedVersion int // 0 means "there is no evaluation of this permit yet"
	Note            string
	Inputs          DeadlineInputs
	Outcome         *DeadlineOutcome
	Request         json.RawMessage
	IdempotencyKey  string
	RequestHash     string
	CorrelationID   string
	Actor           string
}

// Errors of the deadline evaluation.
var (
	ErrDeadlineVersionConflict    = errors.New("licence deadline evaluation: expected_version is stale")
	ErrDeadlineEvaluationNotFound = errors.New("licence deadline evaluation not found")
	ErrPermitFactsNotConfigured   = errors.New("permit facts connector not configured")
	ErrPermitNotFound             = errors.New("permit not found in the permits register")
	ErrRuleResolverNotConfigured  = errors.New("licence deadline rule resolver not configured")
	ErrCalendarNotFound           = errors.New("calendar version not found")
)

// CreateDeadlineEvaluationRequest is the body of POST /v1/licence-deadline-evaluations (and :preview). It carries
// identifiers only: no date, offset, calendar, time zone or rule can be sent, because none of them is the tenant's.
type CreateDeadlineEvaluationRequest struct {
	LegalEntityID           string `json:"legal_entity_id"`
	PermitID                string `json:"permit_id"`
	ApplicabilityDecisionID string `json:"applicability_decision_id,omitempty"`
	// Jurisdiction, when sent, is an assertion that must equal the permit's; it is checked, never used.
	Jurisdiction string `json:"jurisdiction,omitempty"`
	// ExpectedVersion is the sequence of the latest evaluation of this permit the caller has seen (0 = none yet).
	ExpectedVersion int    `json:"expected_version"`
	Note            string `json:"note,omitempty"`
}

// ForbiddenClockFields are request members that would let a caller write the legal clock. They are refused by name.
var ForbiddenClockFields = []string{"due_date", "due_at", "due_instant", "deadline", "anchor", "anchor_date", "anchor_at", "expiry", "expiry_date",
	"expires_on", "valid_until", "direction", "magnitude", "unit", "offset", "offset_days", "calendar", "calendar_id", "calendar_code",
	"calendar_version", "timezone", "time_zone", "cutoff", "cutoff_time", "rule", "rule_id", "rule_version", "rule_hash", "pack_ref",
	"pack_version", "effective_date", "base_date", "business_day_convention", "as_of", "result", "status"}

// DeadlineChangeReasons says what differs between a permit's latest stored evaluation and a fresh outcome. The server
// derives it from the data; a caller cannot claim a reason. An empty prev yields ChangeInitial.
func DeadlineChangeReasons(prev *LicenceDeadlineEvaluation, in DeadlineInputs, out *DeadlineOutcome) []string {
	if prev == nil {
		return []string{ChangeInitial}
	}
	var rs []string
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	if in.Permit != nil {
		if prev.PermitVersion != nil && *prev.PermitVersion != in.Permit.PermitVersion {
			rs = append(rs, ChangePermitVersion)
		}
		if str(prev.PermitStatus) != in.Permit.Status {
			rs = append(rs, ChangePermitStatus)
		}
		if str(prev.PermitExpiryDate) != in.Permit.ExpiryDate {
			rs = append(rs, ChangePermitExpiry)
		}
	}
	if in.Decision != nil && str(prev.ApplicabilityDecisionID) != in.Decision.ApplicabilityDecisionID {
		rs = append(rs, ChangeApplicability)
	}
	if r := out.Resolution; r != nil {
		var pr RuleResolution
		if prev.Resolution != nil {
			pr = *prev.Resolution
		}
		if pr.RuleID != r.RuleID || pr.RuleVersion != r.RuleVersion || pr.RuleHash != r.RuleHash || pr.PackRef != r.PackRef || pr.PackVersion != r.PackVersion {
			rs = append(rs, ChangeRuleVersion)
		}
		if pr.CalendarCode != r.CalendarCode || pr.CalendarVersion != r.CalendarVersion {
			rs = append(rs, ChangeCalendarVersion)
		}
	}
	if prev.Result != out.Result {
		rs = append(rs, ChangeResultChanged)
	}
	if len(rs) == 0 {
		rs = append(rs, ChangeResultChanged)
	}
	return rs
}
