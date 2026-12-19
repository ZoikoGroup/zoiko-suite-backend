package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Deadline rule schema v2 (CTO directive Q7; ADR-0001).
//
// A v2 rule states its offset as a DIRECTION (BEFORE or AFTER) and a
// NON-NEGATIVE MAGNITUDE. It never uses a signed offset. Everything a date
// calculation depends on is a mandatory field of the rule: there is no default
// offset, unit, convention, calendar, time zone or cutoff, and a rule missing
// any of them is rejected when it is drafted. At evaluation time anything that
// cannot be resolved without guessing (a missing or unpublished calendar, a
// time zone that is not an unambiguous IANA region, a rule whose time zone or
// cutoff disagrees with its pinned calendar) yields NOT_CONFIGURED and NO date.
//
// Legacy (schema v1) rules are untouched: CalculateDueDate is not changed in
// behaviour, and AFTER is only ever implied for them, never stored.

const (
	DeadlineSchemaV1 = 1
	DeadlineSchemaV2 = 2

	// DeadlineEngineVersion is part of every receipt hash, so a change to the
	// arithmetic is a new engine version and never silently changes a hash.
	DeadlineEngineVersion = "deadline-engine/1"
)

// Offset direction.
const (
	DirectionBefore = "BEFORE"
	DirectionAfter  = "AFTER"
)

// Anchor kinds. AnchorKindOther is an approved extension point: it requires a
// non-empty anchor_label naming the approved date.
const (
	AnchorKindExpiry = "EXPIRY_DATE"
	AnchorKindIssue  = "ISSUE_DATE"
	AnchorKindEvent  = "EVENT_DATE"
	AnchorKindOther  = "OTHER_APPROVED_DATE"
)

// Offset units.
const (
	UnitCalendarDay = "CALENDAR_DAY"
	UnitBusinessDay = "BUSINESS_DAY"
	UnitMonth       = "MONTH"
	UnitYear        = "YEAR"
)

// Inclusion convention. EXCLUSIVE: the anchor day is not counted, so N units
// after is anchor + N units. INCLUSIVE: the anchor day is counted as part of
// the period, so the boundary is one day (one business day for BUSINESS_DAY,
// i.e. N-1 steps) closer to the anchor than EXCLUSIVE.
const (
	InclusionInclusive = "INCLUSIVE"
	InclusionExclusive = "EXCLUSIVE"
)

// Month-end and leap-year behaviour for MONTH and YEAR units when the target
// month has no such day (31 January + 1 month; 29 February + 1 year).
const (
	MonthEndClamp         = "CLAMP_TO_LAST_DAY"
	MonthEndRollNextMonth = "ROLL_TO_FIRST_OF_NEXT_MONTH"
)

// Adjustment of the statutory date when it is not a business day.
const (
	AdjustmentNone   = "NONE"
	AdjustmentNextBD = "NEXT_BUSINESS_DAY"
	AdjustmentPrevBD = "PREVIOUS_BUSINESS_DAY"
)

// Evaluation statuses.
const (
	DeadlineCalculated    = "CALCULATED"
	DeadlineNotConfigured = "NOT_CONFIGURED"
	DeadlineNotChecked    = "NOT_CHECKED"
)

// Bounds. A magnitude beyond these is a mistake, not a rule.
const (
	maxDeadlineDays   = 3660
	maxDeadlineMonths = 600
	maxDeadlineYears  = 100
)

// DeadlineSpec is the v2 offset definition of an obligation rule.
type DeadlineSpec struct {
	AnchorKind          string `json:"anchor_kind"`
	AnchorLabel         string `json:"anchor_label,omitempty"`
	Direction           string `json:"direction"`
	Magnitude           *int   `json:"magnitude"`
	Unit                string `json:"unit"`
	Inclusion           string `json:"inclusion"`
	MonthEndBehaviour   string `json:"month_end_behaviour"`
	CalendarID          string `json:"calendar_id"`
	CalendarVersion     int    `json:"calendar_version"`
	AdjustmentDirection string `json:"adjustment_direction"`
	Timezone            string `json:"timezone"`
	CutoffTime          string `json:"cutoff_time"`
}

var ianaZoneRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+\-]*(/[A-Za-z0-9_+\-]+)+$`)

// UnambiguousIANAZone reports whether tz names one IANA region zone. Empty,
// "Local", bare abbreviations (EST, CET) and fixed offsets are ambiguous.
func UnambiguousIANAZone(tz string) bool {
	if tz == "UTC" {
		return true
	}
	if !ianaZoneRe.MatchString(tz) {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

// ValidateDeadlineSpec rejects a v2 spec with a negative magnitude or any
// missing or unknown mandatory field. It never fills a default.
func ValidateDeadlineSpec(s DeadlineSpec) error {
	switch s.AnchorKind {
	case AnchorKindExpiry, AnchorKindIssue, AnchorKindEvent:
	case AnchorKindOther:
		if strings.TrimSpace(s.AnchorLabel) == "" {
			return oblBad("anchor_label is required when anchor_kind is %s", AnchorKindOther)
		}
	case "":
		return oblBad("anchor_kind is required")
	default:
		return oblBad("anchor_kind must be EXPIRY_DATE, ISSUE_DATE, EVENT_DATE or OTHER_APPROVED_DATE")
	}
	if s.AnchorKind != AnchorKindOther && s.AnchorLabel != "" {
		return oblBad("anchor_label is only meaningful for anchor_kind %s", AnchorKindOther)
	}
	switch s.Direction {
	case DirectionBefore, DirectionAfter:
	case "":
		return oblBad("direction is required (BEFORE or AFTER)")
	default:
		return oblBad("direction must be BEFORE or AFTER")
	}
	if s.Magnitude == nil {
		return oblBad("magnitude is required")
	}
	if *s.Magnitude < 0 {
		return oblBad("magnitude must not be negative: express direction with BEFORE or AFTER")
	}
	switch s.Unit {
	case UnitCalendarDay, UnitBusinessDay:
		if *s.Magnitude > maxDeadlineDays || (s.Unit == UnitBusinessDay && *s.Magnitude > MaxBusinessDayShift) {
			return oblBad("magnitude %d is out of range for unit %s", *s.Magnitude, s.Unit)
		}
	case UnitMonth:
		if *s.Magnitude > maxDeadlineMonths {
			return oblBad("magnitude %d is out of range for unit MONTH", *s.Magnitude)
		}
	case UnitYear:
		if *s.Magnitude > maxDeadlineYears {
			return oblBad("magnitude %d is out of range for unit YEAR", *s.Magnitude)
		}
	case "":
		return oblBad("unit is required")
	default:
		return oblBad("unit must be CALENDAR_DAY, BUSINESS_DAY, MONTH or YEAR")
	}
	switch s.Inclusion {
	case InclusionInclusive:
		if *s.Magnitude == 0 {
			return oblBad("an INCLUSIVE rule needs a magnitude of at least 1 (a zero period counts no day)")
		}
	case InclusionExclusive:
	case "":
		return oblBad("inclusion is required (INCLUSIVE or EXCLUSIVE)")
	default:
		return oblBad("inclusion must be INCLUSIVE or EXCLUSIVE")
	}
	switch s.MonthEndBehaviour {
	case MonthEndClamp, MonthEndRollNextMonth:
	case "":
		return oblBad("month_end_behaviour is required (it also governs 29 February)")
	default:
		return oblBad("month_end_behaviour must be CLAMP_TO_LAST_DAY or ROLL_TO_FIRST_OF_NEXT_MONTH")
	}
	if !calendarCodeRe.MatchString(s.CalendarID) {
		return oblBad("calendar_id is required and must be a valid calendar code")
	}
	if s.CalendarVersion < 1 {
		return oblBad("calendar_version is required (1 or more): a rule pins one calendar version")
	}
	switch s.AdjustmentDirection {
	case AdjustmentNone, AdjustmentNextBD, AdjustmentPrevBD:
	case "":
		return oblBad("adjustment_direction is required (NONE, NEXT_BUSINESS_DAY or PREVIOUS_BUSINESS_DAY)")
	default:
		return oblBad("adjustment_direction must be NONE, NEXT_BUSINESS_DAY or PREVIOUS_BUSINESS_DAY")
	}
	if !UnambiguousIANAZone(s.Timezone) {
		return oblBad("timezone %q is not an unambiguous IANA region zone (e.g. Area/City)", s.Timezone)
	}
	if !hhmmRe.MatchString(s.CutoffTime) {
		return oblBad("cutoff_time is required and must be HH:MM authority-local, got %q", s.CutoffTime)
	}
	return nil
}

// DeadlineInputs are the facts of one evaluation.
type DeadlineInputs struct {
	AnchorDate string `json:"anchor_date"`
}

// DeadlineRuleRef identifies the stored rule an evaluation belongs to.
type DeadlineRuleRef struct {
	RuleID    string `json:"rule_id"`
	Version   int    `json:"rule_version"`
	Published bool   `json:"-"`
}

// DeadlineReceipt is the calculation receipt: what was computed, from what,
// by which rule and calendar, and a hash that is identical for identical input.
type DeadlineReceipt struct {
	EngineVersion   string         `json:"engine_version"`
	SchemaVersion   int            `json:"schema_version"`
	RuleID          string         `json:"rule_id"`
	RuleVersion     int            `json:"rule_version"`
	Spec            DeadlineSpec   `json:"spec"`
	Inputs          DeadlineInputs `json:"inputs"`
	CalendarID      string         `json:"calendar_id"`
	CalendarVersion int            `json:"calendar_version"`
	CalendarDigest  string         `json:"calendar_digest,omitempty"`
	Status          string         `json:"status"`
	StatutoryDate   string         `json:"statutory_date,omitempty"`
	AdjustedDate    string         `json:"adjusted_date,omitempty"`
	DeadlineAt      string         `json:"deadline_at,omitempty"`
	Hash            string         `json:"hash"`
}

// DeadlineResult separates the statutory date (what the offset arithmetic
// yields) from the adjusted date (after the business-day adjustment) and the
// cutoff instant. A NOT_CONFIGURED or NOT_CHECKED result carries no date.
type DeadlineResult struct {
	Status        string          `json:"status"`
	Message       string          `json:"message,omitempty"`
	StatutoryDate string          `json:"statutory_date,omitempty"`
	AdjustedDate  string          `json:"adjusted_date,omitempty"`
	Adjusted      bool            `json:"adjusted"`
	DeadlineAt    *time.Time      `json:"deadline_at,omitempty"`
	Timezone      string          `json:"timezone,omitempty"`
	LocalTimeRule string          `json:"local_time_rule,omitempty"`
	Explanation   []string        `json:"explanation"`
	Receipt       DeadlineReceipt `json:"receipt"`
}

// shiftMonths moves t by a signed number of months under a month-end behaviour.
func shiftMonths(t time.Time, n int, behaviour string) time.Time {
	total := t.Year()*12 + int(t.Month()) - 1 + n
	y := floorDiv(total, 12)
	m := time.Month(total-y*12) + 1
	d := t.Day()
	if dim := daysInMonth(y, m); d > dim {
		if behaviour == MonthEndRollNextMonth {
			return time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC)
		}
		d = dim
	}
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// stepBusinessDays moves n business days in dir (+1/-1) from d, counting only
// business days of cal. It reports false if the calendar has no business days.
func stepBusinessDays(cal *CalendarVersion, d time.Time, dir, n int) (time.Time, bool) {
	for ; n > 0; n-- {
		for i := 0; ; i++ {
			if i >= maxConsecutiveNonBusiness {
				return time.Time{}, false
			}
			d = d.AddDate(0, 0, dir)
			if cal.IsBusinessDay(d) {
				break
			}
		}
	}
	return d, true
}

// EvaluateDeadline computes a v2 deadline. It is a pure function of the spec,
// the rule reference, the inputs and the calendar version: it reads no clock
// and guesses nothing. cal is the calendar version the caller resolved for
// spec.CalendarID and spec.CalendarVersion, or nil when none is available.
func EvaluateDeadline(ref DeadlineRuleRef, spec DeadlineSpec, in DeadlineInputs, cal *CalendarVersion) DeadlineResult {
	res := DeadlineResult{Explanation: []string{}}
	res.Receipt = DeadlineReceipt{EngineVersion: DeadlineEngineVersion, SchemaVersion: DeadlineSchemaV2, RuleID: ref.RuleID, RuleVersion: ref.Version,
		Spec: spec, Inputs: in, CalendarID: spec.CalendarID, CalendarVersion: spec.CalendarVersion}
	step := func(format string, a ...any) { res.Explanation = append(res.Explanation, fmt.Sprintf(format, a...)) }
	finish := func(status, msg string) DeadlineResult {
		res.Status, res.Message = status, msg
		if status != DeadlineCalculated {
			res.StatutoryDate, res.AdjustedDate, res.DeadlineAt, res.Adjusted = "", "", nil, false
			step("%s: %s", status, msg)
		}
		r := &res.Receipt
		r.Status, r.StatutoryDate, r.AdjustedDate = status, res.StatutoryDate, res.AdjustedDate
		if res.DeadlineAt != nil {
			r.DeadlineAt = res.DeadlineAt.UTC().Format(time.RFC3339Nano)
		}
		r.Hash = receiptHash(*r)
		return res
	}

	if !ref.Published {
		return finish(DeadlineNotConfigured, "the rule is not published")
	}
	if err := ValidateDeadlineSpec(spec); err != nil {
		return finish(DeadlineNotConfigured, err.Error())
	}
	if cal == nil {
		return finish(DeadlineNotConfigured, fmt.Sprintf("calendar %q version %d is not available (missing or unpublished)", spec.CalendarID, spec.CalendarVersion))
	}
	res.Receipt.CalendarDigest = cal.ContentDigest
	if cal.CalendarCode != spec.CalendarID || cal.Version != spec.CalendarVersion {
		return finish(DeadlineNotConfigured, fmt.Sprintf("the calendar supplied is %q version %d, not the pinned %q version %d", cal.CalendarCode, cal.Version, spec.CalendarID, spec.CalendarVersion))
	}
	if cal.Timezone != spec.Timezone {
		return finish(DeadlineNotConfigured, fmt.Sprintf("ambiguous time zone: the rule says %q but its pinned calendar says %q", spec.Timezone, cal.Timezone))
	}
	if cal.CutoffTime != nil && *cal.CutoffTime != spec.CutoffTime {
		return finish(DeadlineNotConfigured, fmt.Sprintf("ambiguous cutoff: the rule says %s but its pinned calendar says %s", spec.CutoffTime, *cal.CutoffTime))
	}
	if len(cal.WeekendDays) >= 7 {
		return finish(DeadlineNotConfigured, "the calendar has no business days")
	}
	anchor, ok := parseDate(in.AnchorDate)
	if !ok {
		return finish(DeadlineNotChecked, "anchor_date is required and must be YYYY-MM-DD")
	}
	step("anchor %s = %s", spec.AnchorKind, in.AnchorDate)

	mag := *spec.Magnitude
	sign := 1
	if spec.Direction == DirectionBefore {
		sign = -1
	}
	var stat time.Time
	switch spec.Unit {
	case UnitCalendarDay:
		n := mag
		if spec.Inclusion == InclusionInclusive {
			n--
		}
		stat = anchor.AddDate(0, 0, sign*n)
	case UnitBusinessDay:
		n := mag
		if spec.Inclusion == InclusionInclusive {
			n--
		}
		d, ok := stepBusinessDays(cal, anchor, sign, n)
		if !ok {
			return finish(DeadlineNotConfigured, "no business day found: the calendar has no business days")
		}
		stat = d
	default:
		months := mag
		if spec.Unit == UnitYear {
			months = mag * 12
		}
		stat = shiftMonths(anchor, sign*months, spec.MonthEndBehaviour)
		if spec.Inclusion == InclusionInclusive {
			stat = stat.AddDate(0, 0, -sign)
		}
	}
	step("%s %d %s (%s, %s) = %s", spec.Direction, mag, spec.Unit, spec.Inclusion, spec.MonthEndBehaviour, stat.Format(dateLayout))
	res.StatutoryDate = stat.Format(dateLayout)

	adj := stat
	if spec.AdjustmentDirection != AdjustmentNone {
		dir := 1
		if spec.AdjustmentDirection == AdjustmentPrevBD {
			dir = -1
		}
		for i := 0; !cal.IsBusinessDay(adj); i++ {
			if i >= maxConsecutiveNonBusiness {
				return finish(DeadlineNotConfigured, "no business day found: the calendar has no business days")
			}
			reason, name, _ := cal.NonBusinessDay(adj)
			step("%s is not a business day (%s %s)", adj.Format(dateLayout), reason, name)
			adj = adj.AddDate(0, 0, dir)
		}
		if !adj.Equal(stat) {
			res.Adjusted = true
			step("adjusted %s to %s (%s)", stat.Format(dateLayout), adj.Format(dateLayout), spec.AdjustmentDirection)
		} else {
			step("%s is already a business day", stat.Format(dateLayout))
		}
	}
	res.AdjustedDate = adj.Format(dateLayout)

	loc, err := time.LoadLocation(spec.Timezone)
	if err != nil {
		return finish(DeadlineNotConfigured, "time zone "+spec.Timezone+" cannot be loaded")
	}
	var h, mi int
	fmt.Sscanf(spec.CutoffTime, "%d:%d", &h, &mi)
	at, rule := ResolveLocalInstant(adj.Year(), adj.Month(), adj.Day(), h, mi, 0, 0, loc)
	at = at.UTC()
	res.DeadlineAt, res.Timezone, res.LocalTimeRule = &at, spec.Timezone, rule
	switch rule {
	case LocalTimeNonexistent:
		step("%s on %s does not exist in %s (clocks go forward): the first instant after the gap", spec.CutoffTime, res.AdjustedDate, spec.Timezone)
	case LocalTimeAmbiguous:
		step("%s on %s occurs twice in %s (clocks go back): the earlier occurrence", spec.CutoffTime, res.AdjustedDate, spec.Timezone)
	}
	step("deadline %s (%s local cutoff %s)", at.Format(time.RFC3339Nano), spec.Timezone, spec.CutoffTime)
	return finish(DeadlineCalculated, "")
}

// receiptHash is the SHA-256 of the receipt's canonical JSON with the hash
// field empty. Struct field order fixes the encoding, so it is deterministic.
func receiptHash(r DeadlineReceipt) string {
	r.Hash = ""
	b, _ := json.Marshal(r)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
