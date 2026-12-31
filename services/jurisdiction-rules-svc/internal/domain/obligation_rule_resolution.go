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

// Obligation rule resolution (CTO directive Q8): which PUBLISHED schema-v2 deadline rule is in force for an
// obligation code in a jurisdiction at an instant, with the provenance a certified licence deadline needs.
//
// The resolution is a pure function of the stored rows and the as_of instant the caller names. It reads no clock,
// persists nothing, and fills in nothing: a member the stored rule does not state is left out of the answer and named in
// missing_fields, and the status is then NOT_CONFIGURED (never RESOLVED). A rule that is not PUBLISHED is never a
// candidate. A legacy (schema v1) rule that is the rule in force is reported as UNSUPPORTED_SCHEMA, with only its
// identity: it is never rendered as a v2-looking answer.

// Anchor precision of a v2 rule (migration 000040).
const (
	AnchorPrecisionDate     = "DATE"
	AnchorPrecisionDateTime = "DATETIME"
)

// RuleResolutionSchema names the response contract. Consumers refuse a different value.
const RuleResolutionSchema = "obligation-rule-resolution/1"

// Resolution status. RESOLVED is the only status that states a complete rule.
const (
	RuleResolved       = "RESOLVED"
	RuleNotConfigured  = "NOT_CONFIGURED" // a rule is in force but does not (yet) state everything a deadline needs
	RuleNotChecked     = "NOT_CHECKED"    // nothing certified exists to check against (see Reason)
	RuleResolutionAmbi = "AMBIGUOUS"      // two published rules are in force with nothing to choose between them
)

// Reasons accompany every status other than RESOLVED.
const (
	ReasonNoRule                  = "NO_RULE"
	ReasonUnsupportedJurisdiction = "UNSUPPORTED_JURISDICTION"
	ReasonUnsupportedSchema       = "UNSUPPORTED_SCHEMA"
	ReasonProvenanceIncomplete    = "PROVENANCE_INCOMPLETE"
	ReasonCalendarNotAvailable    = "CALENDAR_NOT_AVAILABLE"
	ReasonCalendarMismatch        = "CALENDAR_MISMATCH"
	ReasonSpecInvalid             = "SPEC_INVALID"
	ReasonAmbiguousRules          = "AMBIGUOUS_RULES"
	ReasonAmbiguousJurisdiction   = "AMBIGUOUS_JURISDICTION"
)

// RuleResolutionRequest is the question. AsOf is mandatory and supplied by the caller (the service reads no clock).
type RuleResolutionRequest struct {
	Jurisdiction   string    `json:"jurisdiction"`
	ObligationCode string    `json:"obligation_code"`
	Regime         string    `json:"regime,omitempty"`
	AsOf           time.Time `json:"-"`
}

// RuleSourceRef is one source a rule cites.
type RuleSourceRef struct {
	SourceID           string
	Authority          string
	Title              string
	OfficialIdentifier string
}

// RuleCandidate is a PUBLISHED obligation rule with the provenance the store holds for it.
type RuleCandidate struct {
	RuleID           string
	JurisdictionID   string
	JurisdictionCode string
	ObligationCode   string
	RuleVersion      int
	SchemaVersion    int
	EffectiveFrom    string // YYYY-MM-DD
	EffectiveTo      string // YYYY-MM-DD, empty when open
	RegimeCode       string
	AnchorPrecision  string
	DeadlineSpec     json.RawMessage
	PublishedBy      string
	PublishedAt      *time.Time
	// The interpretation the rule rests on (APPROVED, by someone other than its author).
	InterpretationApprover   string
	InterpretationApprovedAt *time.Time
	Sources                  []RuleSourceRef
}

// CalendarPin is what the registry holds for the calendar version a rule pins.
type CalendarPin struct {
	Found      bool
	Status     string
	Digest     string
	Timezone   string
	CutoffTime string
}

// PackRelease is the released pack version that contains a rule, when one does.
type PackRelease struct {
	PackRef       string `json:"pack_ref"`
	Version       string `json:"version"`
	PackVersionID string `json:"pack_version_id"`
}

// ResolvedRule is the rule in force. Every member is omitted when it is not stated.
type ResolvedRule struct {
	RuleID        string `json:"rule_id"`
	RuleVersion   int    `json:"rule_version"`
	SchemaVersion int    `json:"schema_version"`

	ContentHash string `json:"content_hash,omitempty"`
	Regime      string `json:"regime,omitempty"`

	AnchorKind        string `json:"anchor_kind,omitempty"`
	AnchorLabel       string `json:"anchor_label,omitempty"`
	AnchorPrecision   string `json:"anchor_precision,omitempty"`
	Direction         string `json:"direction,omitempty"`
	Magnitude         *int   `json:"magnitude,omitempty"`
	Unit              string `json:"unit,omitempty"`
	Inclusion         string `json:"inclusion,omitempty"`
	MonthEndBehaviour string `json:"month_end_behaviour,omitempty"`

	CalendarID          string `json:"calendar_id,omitempty"`
	CalendarVersion     int    `json:"calendar_version,omitempty"`
	CalendarDigest      string `json:"calendar_digest,omitempty"`
	AdjustmentDirection string `json:"adjustment_direction,omitempty"`
	Timezone            string `json:"timezone,omitempty"`
	CutoffTime          string `json:"cutoff_time,omitempty"`

	EffectiveFrom string `json:"effective_from,omitempty"`
	EffectiveTo   string `json:"effective_to,omitempty"`

	SourceCitation string `json:"source_citation,omitempty"`
	// Approver is the principal who published (approved) the rule, a different one from its author; ApprovedAt is when.
	Approver                 string `json:"approver,omitempty"`
	ApprovedAt               string `json:"approved_at,omitempty"`
	InterpretationApprover   string `json:"interpretation_approver,omitempty"`
	InterpretationApprovedAt string `json:"interpretation_approved_at,omitempty"`
}

// RuleResolutionResult is the answer. Rule is present only when a rule is in force.
type RuleResolutionResult struct {
	Schema         string        `json:"schema"`
	Status         string        `json:"status"`
	Reason         string        `json:"reason,omitempty"`
	Detail         string        `json:"detail,omitempty"`
	AsOf           string        `json:"as_of"`
	Jurisdiction   string        `json:"jurisdiction"`
	ObligationCode string        `json:"obligation_code"`
	MissingFields  []string      `json:"missing_fields"`
	Rule           *ResolvedRule `json:"rule,omitempty"`
	Pack           *PackRelease  `json:"pack,omitempty"`
}

func newResolutionResult(req RuleResolutionRequest) RuleResolutionResult {
	return RuleResolutionResult{Schema: RuleResolutionSchema, AsOf: req.AsOf.UTC().Format(time.RFC3339Nano), Jurisdiction: req.Jurisdiction,
		ObligationCode: req.ObligationCode, MissingFields: []string{}}
}

// SelectRuleInForce picks the rule in force on the as_of date (UTC) from the PUBLISHED candidates: the one whose
// effective window contains it and whose effective_from is the latest. Two rules with the same latest effective_from are
// AMBIGUOUS. A newer legacy rule shadows an older v2 rule: it is the rule in force, and it is reported as such.
// It returns the rule (nil when none) or a finished result.
func SelectRuleInForce(req RuleResolutionRequest, jurisdictionRows int, cands []RuleCandidate) (*RuleCandidate, *RuleResolutionResult) {
	out := newResolutionResult(req)
	if jurisdictionRows == 0 {
		out.Status, out.Reason, out.Detail = RuleNotChecked, ReasonUnsupportedJurisdiction, "no jurisdiction has this code"
		return nil, &out
	}
	if jurisdictionRows > 1 {
		out.Status, out.Reason, out.Detail = RuleResolutionAmbi, ReasonAmbiguousJurisdiction, "more than one jurisdiction has this code"
		return nil, &out
	}
	day := req.AsOf.UTC().Format(dateLayout)
	var live []RuleCandidate
	for _, c := range cands {
		if req.Regime != "" && c.RegimeCode != req.Regime {
			continue
		}
		if c.EffectiveFrom > day || (c.EffectiveTo != "" && c.EffectiveTo <= day) {
			continue
		}
		live = append(live, c)
	}
	if len(live) == 0 {
		out.Status, out.Reason, out.Detail = RuleNotChecked, ReasonNoRule, "no published rule is in force for this obligation code at as_of"
		return nil, &out
	}
	sort.SliceStable(live, func(i, j int) bool {
		if live[i].EffectiveFrom != live[j].EffectiveFrom {
			return live[i].EffectiveFrom > live[j].EffectiveFrom
		}
		return live[i].RuleVersion > live[j].RuleVersion
	})
	if len(live) > 1 && live[0].EffectiveFrom == live[1].EffectiveFrom {
		out.Status, out.Reason = RuleResolutionAmbi, ReasonAmbiguousRules
		out.Detail = fmt.Sprintf("rule versions %d and %d are both in force from %s", live[0].RuleVersion, live[1].RuleVersion, live[0].EffectiveFrom)
		return nil, &out
	}
	c := live[0]
	return &c, nil
}

// CitationOf renders the rule's citation from its sources: "authority, title (identifier)" joined by "; ", ordered by
// identifier. It is empty (a missing field) when the rule has no source or any source lacks an official identifier,
// because a citation without the authority's own identifier cannot be checked.
func CitationOf(sources []RuleSourceRef) string {
	if len(sources) == 0 {
		return ""
	}
	parts := make([]string, 0, len(sources))
	for _, s := range sources {
		if strings.TrimSpace(s.OfficialIdentifier) == "" || strings.TrimSpace(s.Authority) == "" || strings.TrimSpace(s.Title) == "" {
			return ""
		}
		parts = append(parts, fmt.Sprintf("%s, %s (%s)", s.Authority, s.Title, s.OfficialIdentifier))
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

// RuleContentHash fingerprints everything a published rule states: it is stable because a published rule is immutable.
func RuleContentHash(c RuleCandidate, spec DeadlineSpec) string {
	ids := make([]string, 0, len(c.Sources))
	for _, s := range c.Sources {
		ids = append(ids, s.SourceID)
	}
	sort.Strings(ids)
	doc := struct {
		Schema          string       `json:"schema"`
		RuleID          string       `json:"rule_id"`
		Jurisdiction    string       `json:"jurisdiction"`
		ObligationCode  string       `json:"obligation_code"`
		RuleVersion     int          `json:"rule_version"`
		SchemaVersion   int          `json:"schema_version"`
		EffectiveFrom   string       `json:"effective_from"`
		EffectiveTo     string       `json:"effective_to"`
		Regime          string       `json:"regime"`
		AnchorPrecision string       `json:"anchor_precision"`
		Spec            DeadlineSpec `json:"spec"`
		SourceIDs       []string     `json:"source_ids"`
		PublishedBy     string       `json:"published_by"`
	}{"rule-content/1", c.RuleID, c.JurisdictionCode, c.ObligationCode, c.RuleVersion, c.SchemaVersion, c.EffectiveFrom, c.EffectiveTo,
		c.RegimeCode, c.AnchorPrecision, spec, ids, c.PublishedBy}
	b, _ := json.Marshal(doc)
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// BuildRuleResolution states the selected rule. cal is what the registry holds for the calendar version the rule pins
// (nil when the caller could not look it up); pack is the released pack version that contains the rule, if any.
func BuildRuleResolution(req RuleResolutionRequest, c RuleCandidate, cal *CalendarPin, pack *PackRelease) RuleResolutionResult {
	out := newResolutionResult(req)
	if c.SchemaVersion < DeadlineSchemaV2 || len(c.DeadlineSpec) == 0 {
		out.Status, out.Reason = RuleNotChecked, ReasonUnsupportedSchema
		out.Detail = "the rule in force is a legacy (schema v1) rule; evaluate it with POST /v1/obligation-calculations:calculate"
		out.Rule = &ResolvedRule{RuleID: c.RuleID, RuleVersion: c.RuleVersion, SchemaVersion: c.SchemaVersion}
		return out
	}
	var spec DeadlineSpec
	dec := json.NewDecoder(strings.NewReader(string(c.DeadlineSpec)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil || ValidateDeadlineSpec(spec) != nil {
		out.Status, out.Reason, out.Detail = RuleNotConfigured, ReasonSpecInvalid, "the stored deadline spec is not a valid schema-v2 spec"
		out.Rule = &ResolvedRule{RuleID: c.RuleID, RuleVersion: c.RuleVersion, SchemaVersion: c.SchemaVersion}
		out.MissingFields = []string{"deadline_spec"}
		return out
	}
	r := &ResolvedRule{RuleID: c.RuleID, RuleVersion: c.RuleVersion, SchemaVersion: c.SchemaVersion,
		ContentHash: RuleContentHash(c, spec), Regime: c.RegimeCode, AnchorKind: spec.AnchorKind, AnchorLabel: spec.AnchorLabel, AnchorPrecision: c.AnchorPrecision,
		Direction: spec.Direction, Magnitude: spec.Magnitude, Unit: spec.Unit, Inclusion: spec.Inclusion, MonthEndBehaviour: spec.MonthEndBehaviour,
		CalendarID: spec.CalendarID, CalendarVersion: spec.CalendarVersion, AdjustmentDirection: spec.AdjustmentDirection, Timezone: spec.Timezone,
		CutoffTime: spec.CutoffTime, EffectiveFrom: c.EffectiveFrom, EffectiveTo: c.EffectiveTo, SourceCitation: CitationOf(c.Sources),
		Approver: strings.TrimSpace(c.PublishedBy), InterpretationApprover: strings.TrimSpace(c.InterpretationApprover)}
	if c.PublishedAt != nil {
		r.ApprovedAt = c.PublishedAt.UTC().Format(time.RFC3339Nano)
	}
	if c.InterpretationApprovedAt != nil {
		r.InterpretationApprovedAt = c.InterpretationApprovedAt.UTC().Format(time.RFC3339Nano)
	}
	var missing []string
	need := func(v, name string) {
		if strings.TrimSpace(v) == "" {
			missing = append(missing, name)
		}
	}
	need(r.Regime, "regime")
	need(r.AnchorPrecision, "anchor_precision")
	need(r.SourceCitation, "source_citation")
	need(r.Approver, "approver")
	need(r.ApprovedAt, "approved_at")
	need(r.EffectiveFrom, "effective_from")
	calendarGap, calendarDetail := "", ""
	switch {
	case cal == nil || !cal.Found:
		calendarGap, calendarDetail = ReasonCalendarNotAvailable, fmt.Sprintf("the pinned calendar %q version %d does not exist", spec.CalendarID, spec.CalendarVersion)
	case cal.Status != "PUBLISHED":
		calendarGap, calendarDetail = ReasonCalendarNotAvailable, fmt.Sprintf("the pinned calendar %q version %d is %s, not PUBLISHED", spec.CalendarID, spec.CalendarVersion, cal.Status)
	case cal.Timezone != spec.Timezone:
		calendarGap, calendarDetail = ReasonCalendarMismatch, fmt.Sprintf("the rule says time zone %q but its pinned calendar says %q", spec.Timezone, cal.Timezone)
	case cal.CutoffTime != "" && cal.CutoffTime != spec.CutoffTime:
		calendarGap, calendarDetail = ReasonCalendarMismatch, fmt.Sprintf("the rule says cutoff %s but its pinned calendar says %s", spec.CutoffTime, cal.CutoffTime)
	default:
		r.CalendarDigest = cal.Digest
		need(r.CalendarDigest, "calendar_digest")
	}
	reason := ReasonProvenanceIncomplete
	if calendarGap != "" {
		missing = append(missing, "calendar_version")
		if len(missing) == 1 {
			reason = calendarGap
		}
	}
	if len(missing) > 0 {
		out.Status, out.Reason, out.MissingFields = RuleNotConfigured, reason, missing
		out.Detail = "the rule does not state: " + strings.Join(missing, ", ")
		if calendarDetail != "" {
			out.Detail = calendarDetail + "; " + out.Detail
		}
	} else {
		out.Status = RuleResolved
	}
	out.Rule, out.Pack = r, pack
	return out
}
