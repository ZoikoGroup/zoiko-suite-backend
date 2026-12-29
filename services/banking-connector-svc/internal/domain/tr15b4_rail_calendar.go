package domain

// Rail calendar profiles (tracker TR-15b4a; CTO directive ZS-FIN-CTO-003 Q4; SPEC_DEVIATIONS B19).
//
// Q4: "Before a certified versioned bank/rail calendar exists, allow drafts only, never real dispatch. Banking-connector-svc
// owns timezone, holidays, cut-offs, value-date eligibility, effective dates, DST and update provenance; Operations
// maintains certified profile. Check at approval and dispatch. Distinguish requested value date from execution date; some
// rails cannot guarantee value date." Acceptance: "Unknown calendar, stale profile, unsupported date, holiday or missed
// deadline refuses; no silent roll forward; test DST, midnight, weekends and same-day cutoff."
// ZS-FIN-CTO-002 T3: "rail calendars with version, effective dates, timezone, exceptional closures and 24/7
// capabilities ... Where missing/expired, block affected execution." Banking spec: "Scheme/provider cut-off, holiday and
// value-date capability are server-resolved and evidence-versioned."
//
// A profile is the certified calendar of the payments one bank makes in one currency: the rail it uses, the rail's time
// zone and same-day cut-off, whether it guarantees the value date, its exceptional closures and the window it is
// certified for. Its holidays are not kept here as a second source: the profile pins one published REF-10 business
// calendar version (jurisdiction-rules-svc) by code, version and content digest, and stores a snapshot of exactly that
// version, taken when the profile is proposed, so the checker approves what will be applied and an answer never depends
// on REF-10 being reachable. Profiles are proposed by one principal and approved by another; their terms never change.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Availability of a rail.
const (
	RailBusinessDays = "BUSINESS_DAYS" // runs on the pinned calendar's business days, until its cut-off
	RailAlways       = "ALWAYS"        // 24/7: no weekend, holiday or cut-off; exceptional closures still apply
)

// Profile states.
const (
	RailProfilePending    = "PENDING_APPROVAL"
	RailProfileActive     = "ACTIVE"
	RailProfileRejected   = "REJECTED"
	RailProfileRevoked    = "REVOKED"
	RailProfileSuperseded = "SUPERSEDED"
)

// Decision reasons. An empty reason is an eligible date.
const (
	RailReasonCalendarUnknown     = "calendar_unknown"    // no active profile for the bank and currency
	RailReasonCalendarAmbiguous   = "calendar_ambiguous"  // more than one active profile covers the date (never, by approval)
	RailReasonDateNotCovered      = "date_not_covered"    // profiles exist, none certified for the date (a stale profile)
	RailReasonDateInPast          = "date_in_past"        // before today in the rail's time zone
	RailReasonNonBusinessDay      = "non_business_day"    // weekend, holiday or exceptional closure
	RailReasonCutoffPassed        = "cutoff_passed"       // today, at or after the rail's cut-off
	RailReasonCutoffUnresolvable  = "cutoff_unresolvable" // the cut-off clock time does not exist on that date (DST gap)
	RailNonBusinessWeekend        = "WEEKEND"
	RailNonBusinessHoliday        = "HOLIDAY"
	RailNonBusinessClosure        = "CLOSURE"
	maxRailClosures               = 366
	maxRailTextLen                = 2000
	railDigestVersion             = "v1"
	railCutoffSearchWindow        = 3 * time.Hour
	railCutoffSearchStep          = 15 * time.Minute
	railHolidayCalendarCodeMaxLen = 64
)

var (
	ErrRailProfileInvalid       = errors.New("invalid rail calendar profile")
	ErrRailProfileNotFound      = errors.New("rail calendar profile not found")
	ErrRailProfileNotPending    = errors.New("the rail calendar profile is already decided")
	ErrRailProfileNotRevocable  = errors.New("only an active rail calendar profile can be revoked")
	ErrRailProfileSelfApproval  = errors.New("a rail calendar profile is approved by someone other than its proposer")
	ErrRailProfileOverlap       = errors.New("an active rail calendar profile for this bank and currency already covers part of this window; name it in supersedes_profile_id")
	ErrRailProfileSupersede     = errors.New("supersedes_profile_id must name an active profile of the same bank and currency")
	ErrRailProfileRequestReused = errors.New("this request key was already used for a different rail calendar profile")
	ErrRailDateInvalid          = errors.New("execution_date must be a calendar date written YYYY-MM-DD")
	// ErrHolidayCalendarMismatch: the pinned REF-10 version is not the one the proposer declared, is not published, or
	// cannot certify the profile's window.
	ErrHolidayCalendarMismatch = errors.New("the pinned REF-10 holiday calendar does not match the profile")
	// ErrHolidayCalendarUnavailable: jurisdiction-rules-svc could not be asked; the profile is not proposed (fail closed).
	ErrHolidayCalendarUnavailable = errors.New("the REF-10 holiday calendar service is unavailable")
)

var (
	railCurrencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	railCodeRe     = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_]{1,63}$`)
	railCutoffRe   = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

// HolidayCalendarSnapshot is the pinned REF-10 business calendar version as it was read when the profile was proposed.
type HolidayCalendarSnapshot struct {
	CalendarCode  string            `json:"calendar_code"`
	Version       int               `json:"version"`
	ContentDigest string            `json:"content_digest"`
	EffectiveFrom string            `json:"effective_from"`
	Timezone      string            `json:"timezone"`
	WeekendDays   []int             `json:"weekend_days"`
	Holidays      []SnapshotHoliday `json:"holidays"`
}

// SnapshotHoliday is one holiday of the pinned version; it is non-business on its observed date when REF-10 moved it.
type SnapshotHoliday struct {
	Date         string `json:"date"`
	Name         string `json:"name"`
	ObservedDate string `json:"observed_date,omitempty"`
}

// ObservedOn is the date the holiday is a non-business day (REF-10's rule).
func (h SnapshotHoliday) ObservedOn() string {
	if h.ObservedDate != "" {
		return h.ObservedDate
	}
	return h.Date
}

// RailCalendarProfile is one certified (or proposed) calendar of a bank's payments in a currency.
type RailCalendarProfile struct {
	ProfileID           string                   `json:"profile_id"`
	TenantID            string                   `json:"tenant_id"`
	BankIdentifier      string                   `json:"bank_identifier"`
	CurrencyCode        string                   `json:"currency_code"`
	RailCode            string                   `json:"rail_code"`
	Availability        string                   `json:"availability"`
	Timezone            string                   `json:"timezone"`
	CutoffTime          string                   `json:"cutoff_time,omitempty"`
	ValueDateGuaranteed bool                     `json:"value_date_guaranteed"`
	HolidayCalendar     *HolidayCalendarSnapshot `json:"holiday_calendar,omitempty"`
	ClosureDates        []string                 `json:"closure_dates"`
	EffectiveFrom       string                   `json:"effective_from"`
	EffectiveTo         string                   `json:"effective_to"`
	SupersedesProfileID string                   `json:"supersedes_profile_id,omitempty"`
	EvidenceRef         string                   `json:"evidence_ref"`
	Reason              string                   `json:"reason"`
	ContentDigest       string                   `json:"content_digest"`
	Status              string                   `json:"status"`
	ProposedBy          string                   `json:"proposed_by"`
	DecidedBy           *string                  `json:"decided_by,omitempty"`
	DecidedAt           *time.Time               `json:"decided_at,omitempty"`
	DecisionNote        string                   `json:"decision_note,omitempty"`
	RevokedBy           *string                  `json:"revoked_by,omitempty"`
	RevokedAt           *time.Time               `json:"revoked_at,omitempty"`
	RevokeReason        string                   `json:"revoke_reason,omitempty"`
	SupersededBy        *string                  `json:"superseded_by_profile_id,omitempty"`
	SupersededAt        *time.Time               `json:"superseded_at,omitempty"`
	CreatedAt           time.Time                `json:"created_at"`
}

// ProposeRailCalendarParams proposes a profile. The holiday calendar is named by code, version and the content digest
// the proposer reviewed; the service reads that version from REF-10 and refuses it if it differs.
type ProposeRailCalendarParams struct {
	TenantID, BankIdentifier, CurrencyCode, RailCode, Availability, Timezone, CutoffTime string
	ValueDateGuaranteed                                                                  bool
	HolidayCalendarCode                                                                  string
	HolidayCalendarVersion                                                               int
	HolidayCalendarDigest                                                                string
	ClosureDates                                                                         []string
	EffectiveFrom, EffectiveTo                                                           string
	SupersedesProfileID                                                                  string
	EvidenceRef, Reason, ProposedBy, RequestKey                                          string
}

func railInvalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrRailProfileInvalid, fmt.Sprintf(format, a...))
}

func parseRailDate(s string) (time.Time, bool) {
	d, err := time.Parse(time.DateOnly, s)
	return d, err == nil && d.Format(time.DateOnly) == s
}

// LoadRailLocation loads an IANA time zone; "Local" and "" are refused because they mean whatever the server runs in.
func LoadRailLocation(tz string) (*time.Location, error) {
	if strings.TrimSpace(tz) == "" || tz == "Local" {
		return nil, railInvalid("timezone must be an IANA time zone name")
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, railInvalid("timezone %q is not an IANA time zone", tz)
	}
	return loc, nil
}

// Normalize trims and upper-cases what is case-insensitive, sorts and de-duplicates closures. Call before Validate.
func (p *ProposeRailCalendarParams) Normalize() {
	p.BankIdentifier = strings.TrimSpace(p.BankIdentifier)
	p.CurrencyCode = strings.ToUpper(strings.TrimSpace(p.CurrencyCode))
	p.RailCode = strings.ToUpper(strings.TrimSpace(p.RailCode))
	p.Availability = strings.ToUpper(strings.TrimSpace(p.Availability))
	p.Timezone = strings.TrimSpace(p.Timezone)
	p.CutoffTime = strings.TrimSpace(p.CutoffTime)
	p.HolidayCalendarCode = strings.TrimSpace(p.HolidayCalendarCode)
	p.HolidayCalendarDigest = strings.TrimSpace(p.HolidayCalendarDigest)
	p.SupersedesProfileID = strings.TrimSpace(p.SupersedesProfileID)
	p.EvidenceRef = strings.TrimSpace(p.EvidenceRef)
	p.Reason = strings.TrimSpace(p.Reason)
	p.RequestKey = strings.TrimSpace(p.RequestKey)
	seen := map[string]bool{}
	out := make([]string, 0, len(p.ClosureDates))
	for _, d := range p.ClosureDates {
		d = strings.TrimSpace(d)
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	p.ClosureDates = out
}

// Validate checks the proposal's own terms (the holiday calendar is checked against REF-10 by ValidateSnapshot).
func (p *ProposeRailCalendarParams) Validate() error {
	switch {
	case p.TenantID == "":
		return railInvalid("tenant is required")
	case p.BankIdentifier == "" || len(p.BankIdentifier) > 100:
		return railInvalid("bank_identifier is required (at most 100 characters)")
	case !railCurrencyRe.MatchString(p.CurrencyCode):
		return railInvalid("currency_code must be an ISO 4217 code")
	case !railCodeRe.MatchString(p.RailCode):
		return railInvalid("rail_code must be 2 to 64 upper-case letters, digits or underscores")
	case p.Availability != RailBusinessDays && p.Availability != RailAlways:
		return railInvalid("availability must be BUSINESS_DAYS or ALWAYS")
	case p.EvidenceRef == "" || len(p.EvidenceRef) > maxRailTextLen:
		return railInvalid("evidence_ref is required: the certified bank or scheme source of these facts")
	case p.Reason == "" || len(p.Reason) > maxRailTextLen:
		return railInvalid("reason is required")
	case p.ProposedBy == "":
		return railInvalid("the proposer is required")
	case p.RequestKey == "" || len(p.RequestKey) > 200:
		return railInvalid("an Idempotency-Key of at most 200 characters is required")
	}
	if _, err := LoadRailLocation(p.Timezone); err != nil {
		return err
	}
	from, ok1 := parseRailDate(p.EffectiveFrom)
	to, ok2 := parseRailDate(p.EffectiveTo)
	if !ok1 || !ok2 {
		return railInvalid("effective_from and effective_to are required, written YYYY-MM-DD")
	}
	if to.Before(from) {
		return railInvalid("effective_to is before effective_from")
	}
	if p.Availability == RailBusinessDays {
		if !railCutoffRe.MatchString(p.CutoffTime) {
			return railInvalid("a BUSINESS_DAYS rail needs cutoff_time written HH:MM (24-hour, rail-local)")
		}
		if p.HolidayCalendarCode == "" || len(p.HolidayCalendarCode) > railHolidayCalendarCodeMaxLen || p.HolidayCalendarVersion < 1 || p.HolidayCalendarDigest == "" {
			return railInvalid("a BUSINESS_DAYS rail pins a published REF-10 holiday calendar: holiday_calendar_code, holiday_calendar_version and holiday_calendar_digest")
		}
	} else if p.CutoffTime != "" || p.HolidayCalendarCode != "" || p.HolidayCalendarVersion != 0 || p.HolidayCalendarDigest != "" {
		return railInvalid("an ALWAYS (24/7) rail has no cut-off and no holiday calendar")
	}
	if len(p.ClosureDates) > maxRailClosures {
		return railInvalid("at most %d closure dates", maxRailClosures)
	}
	for _, c := range p.ClosureDates {
		d, ok := parseRailDate(c)
		if !ok {
			return railInvalid("closure date %q must be written YYYY-MM-DD", c)
		}
		if d.Before(from) || d.After(to) {
			return railInvalid("closure date %s is outside the profile's window", c)
		}
	}
	return nil
}

// ValidateSnapshot checks the REF-10 version read for the proposal: exactly the pinned one, well formed, governing the
// whole window, and listing holidays as far as the window reaches. A version that lists no holidays, or none in the
// window's last year, cannot certify that year: dates there would read as business days only because nobody listed
// their holidays.
func (p *ProposeRailCalendarParams) ValidateSnapshot(s *HolidayCalendarSnapshot) error {
	if p.Availability != RailBusinessDays {
		if s != nil {
			return railInvalid("an ALWAYS rail has no holiday calendar")
		}
		return nil
	}
	if s == nil {
		return fmt.Errorf("%w: no snapshot", ErrHolidayCalendarMismatch)
	}
	if s.CalendarCode != p.HolidayCalendarCode || s.Version != p.HolidayCalendarVersion || s.ContentDigest != p.HolidayCalendarDigest {
		return fmt.Errorf("%w: REF-10 has %s version %d with digest %s, the proposal declares %s version %d with digest %s",
			ErrHolidayCalendarMismatch, s.CalendarCode, s.Version, s.ContentDigest, p.HolidayCalendarCode, p.HolidayCalendarVersion, p.HolidayCalendarDigest)
	}
	seen := map[int]bool{}
	for _, d := range s.WeekendDays {
		if d < 0 || d > 6 || seen[d] {
			return fmt.Errorf("%w: weekend days must be distinct days 0 (Sunday) to 6", ErrHolidayCalendarMismatch)
		}
		seen[d] = true
	}
	if len(s.WeekendDays) > 6 {
		return fmt.Errorf("%w: a calendar with no business day", ErrHolidayCalendarMismatch)
	}
	versionFrom, ok := parseRailDate(s.EffectiveFrom)
	if !ok {
		return fmt.Errorf("%w: effective_from %q", ErrHolidayCalendarMismatch, s.EffectiveFrom)
	}
	from, _ := parseRailDate(p.EffectiveFrom)
	to, _ := parseRailDate(p.EffectiveTo)
	if from.Before(versionFrom) {
		return fmt.Errorf("%w: version %d governs dates from %s; the profile starts %s", ErrHolidayCalendarMismatch, s.Version, s.EffectiveFrom, p.EffectiveFrom)
	}
	last := ""
	for _, h := range s.Holidays {
		if _, ok := parseRailDate(h.Date); !ok {
			return fmt.Errorf("%w: holiday date %q", ErrHolidayCalendarMismatch, h.Date)
		}
		if h.ObservedDate != "" {
			if _, ok := parseRailDate(h.ObservedDate); !ok {
				return fmt.Errorf("%w: observed date %q", ErrHolidayCalendarMismatch, h.ObservedDate)
			}
		}
		if o := h.ObservedOn(); o > last {
			last = o
		}
	}
	if last == "" {
		return fmt.Errorf("%w: version %d lists no holidays, so it cannot certify any year", ErrHolidayCalendarMismatch, s.Version)
	}
	if lastYear, _ := strconv.Atoi(last[:4]); to.Year() > lastYear {
		return fmt.Errorf("%w: version %d lists holidays only through %d; the profile runs to %s", ErrHolidayCalendarMismatch, s.Version, lastYear, p.EffectiveTo)
	}
	return nil
}

// RailContentDigest is the digest of everything a profile says, snapshot included: two profiles with the same digest give
// the same answers. A consumer that binds a profile binds this digest.
func RailContentDigest(p ProposeRailCalendarParams, s *HolidayCalendarSnapshot) string {
	var snap any
	if s != nil {
		wk := append([]int{}, s.WeekendDays...)
		sort.Ints(wk)
		hs := append([]SnapshotHoliday(nil), s.Holidays...)
		sort.Slice(hs, func(i, j int) bool {
			if hs[i].Date != hs[j].Date {
				return hs[i].Date < hs[j].Date
			}
			return hs[i].Name < hs[j].Name
		})
		snap = map[string]any{"calendar_code": s.CalendarCode, "version": s.Version, "content_digest": s.ContentDigest,
			"effective_from": s.EffectiveFrom, "timezone": s.Timezone, "weekend_days": wk, "holidays": hs}
	}
	closures := append([]string{}, p.ClosureDates...)
	sort.Strings(closures)
	raw, _ := json.Marshal(map[string]any{
		"bank_identifier": p.BankIdentifier, "currency_code": p.CurrencyCode, "rail_code": p.RailCode, "availability": p.Availability,
		"timezone": p.Timezone, "cutoff_time": p.CutoffTime, "value_date_guaranteed": p.ValueDateGuaranteed, "holiday_calendar": snap,
		"closure_dates": closures, "effective_from": p.EffectiveFrom, "effective_to": p.EffectiveTo, "supersedes_profile_id": p.SupersedesProfileID,
		"evidence_ref": p.EvidenceRef,
	})
	sum := sha256.Sum256(raw)
	return railDigestVersion + ":sha256:" + hex.EncodeToString(sum[:])
}

// RailHolidayProvenance names the REF-10 version a decision applied.
type RailHolidayProvenance struct {
	CalendarCode  string `json:"calendar_code"`
	Version       int    `json:"version"`
	ContentDigest string `json:"content_digest"`
}

// RailDecision is the answer to "may a payment of this bank and currency execute on this date, now?". It never names a
// different date: a refused date is refused, not rolled.
type RailDecision struct {
	Eligible      bool   `json:"eligible"`
	Reason        string `json:"reason,omitempty"`
	NonBusiness   string `json:"non_business,omitempty"` // WEEKEND, HOLIDAY or CLOSURE with non_business_day
	HolidayName   string `json:"holiday_name,omitempty"`
	Detail        string `json:"detail,omitempty"`
	BankID        string `json:"bank_identifier"`
	CurrencyCode  string `json:"currency_code"`
	ExecutionDate string `json:"execution_date"`
	// LocalDate is today in the rail's time zone; DueToday is ExecutionDate == LocalDate (a dispatch must be due today:
	// a future date is eligible for approval, not for sending).
	LocalDate           string                 `json:"local_date,omitempty"`
	DueToday            bool                   `json:"due_today"`
	Timezone            string                 `json:"timezone,omitempty"`
	CutoffAt            *time.Time             `json:"cutoff_at,omitempty"`
	ValueDateGuaranteed bool                   `json:"value_date_guaranteed"`
	ProfileID           string                 `json:"profile_id,omitempty"`
	ProfileDigest       string                 `json:"profile_digest,omitempty"`
	RailCode            string                 `json:"rail_code,omitempty"`
	HolidayCalendar     *RailHolidayProvenance `json:"holiday_calendar,omitempty"`
	EvaluatedAt         time.Time              `json:"evaluated_at"`
}

// ParseExecutionDate accepts only a calendar date written YYYY-MM-DD.
func ParseExecutionDate(s string) (time.Time, error) {
	d, ok := parseRailDate(s)
	if !ok {
		return time.Time{}, ErrRailDateInvalid
	}
	return d, nil
}

// CutoffInstant is the instant a rail-local "HH:MM" occurs on date in loc. A clock time a DST change skips does not
// occur (ok=false); one a DST change repeats occurs twice and the earlier instant is the cut-off, the stricter reading.
func CutoffInstant(date time.Time, hhmm string, loc *time.Location) (time.Time, bool) {
	if !railCutoffRe.MatchString(hhmm) {
		return time.Time{}, false
	}
	h, _ := strconv.Atoi(hhmm[:2])
	m, _ := strconv.Atoi(hhmm[3:])
	y, mo, d := date.Date()
	guess := time.Date(y, mo, d, h, m, 0, 0, loc)
	var best time.Time
	found := false
	for off := -railCutoffSearchWindow; off <= railCutoffSearchWindow; off += railCutoffSearchStep {
		c := guess.Add(off).In(loc)
		cy, cmo, cd := c.Date()
		if cy == y && cmo == mo && cd == d && c.Hour() == h && c.Minute() == m && c.Second() == 0 {
			if !found || c.Before(best) {
				best, found = c, true
			}
		}
	}
	return best.UTC(), found
}

// EvaluateRailDate decides one execution date against one active profile, at now. Checks run in a fixed order: past,
// window, closure, weekend, holiday, cut-off.
func EvaluateRailDate(p *RailCalendarProfile, executionDate string, now time.Time) (RailDecision, error) {
	date, err := ParseExecutionDate(executionDate)
	if err != nil {
		return RailDecision{}, err
	}
	loc, err := LoadRailLocation(p.Timezone)
	if err != nil {
		return RailDecision{}, err
	}
	localNow := now.In(loc)
	ly, lm, ld := localNow.Date()
	today := time.Date(ly, lm, ld, 0, 0, 0, 0, time.UTC)
	dec := RailDecision{
		BankID: p.BankIdentifier, CurrencyCode: p.CurrencyCode, ExecutionDate: executionDate, LocalDate: today.Format(time.DateOnly),
		DueToday: date.Equal(today), Timezone: p.Timezone, ValueDateGuaranteed: p.ValueDateGuaranteed, ProfileID: p.ProfileID,
		ProfileDigest: p.ContentDigest, RailCode: p.RailCode, EvaluatedAt: now.UTC(),
	}
	if s := p.HolidayCalendar; s != nil {
		dec.HolidayCalendar = &RailHolidayProvenance{CalendarCode: s.CalendarCode, Version: s.Version, ContentDigest: s.ContentDigest}
	}
	refuse := func(reason, detail string) (RailDecision, error) {
		dec.Reason, dec.Detail = reason, detail
		return dec, nil
	}
	if date.Before(today) {
		return refuse(RailReasonDateInPast, "the execution date is before today ("+dec.LocalDate+") in "+p.Timezone)
	}
	if executionDate < p.EffectiveFrom || executionDate > p.EffectiveTo {
		return refuse(RailReasonDateNotCovered, "the profile is certified for "+p.EffectiveFrom+" to "+p.EffectiveTo)
	}
	for _, c := range p.ClosureDates {
		if c == executionDate {
			dec.NonBusiness = RailNonBusinessClosure
			return refuse(RailReasonNonBusinessDay, "an exceptional closure of the rail")
		}
	}
	if p.Availability == RailAlways {
		dec.Eligible = true
		return dec, nil
	}
	s := p.HolidayCalendar
	if s == nil {
		return RailDecision{}, railInvalid("a BUSINESS_DAYS profile without its holiday calendar")
	}
	for _, w := range s.WeekendDays {
		if int(date.Weekday()) == w {
			dec.NonBusiness = RailNonBusinessWeekend
			return refuse(RailReasonNonBusinessDay, "a weekend day of "+s.CalendarCode)
		}
	}
	for _, h := range s.Holidays {
		if h.ObservedOn() == executionDate {
			dec.NonBusiness, dec.HolidayName = RailNonBusinessHoliday, h.Name
			return refuse(RailReasonNonBusinessDay, "a holiday of "+s.CalendarCode+" version "+strconv.Itoa(s.Version))
		}
	}
	cutoff, ok := CutoffInstant(date, p.CutoffTime, loc)
	if !ok {
		return refuse(RailReasonCutoffUnresolvable, "the cut-off "+p.CutoffTime+" does not occur on "+executionDate+" in "+p.Timezone)
	}
	dec.CutoffAt = &cutoff
	// Only a date due today can be past its cut-off: a later date's cut-off instant is on that later local date.
	if !now.Before(cutoff) {
		return refuse(RailReasonCutoffPassed, "the rail's cut-off was "+cutoff.Format(time.RFC3339))
	}
	dec.Eligible = true
	return dec, nil
}

// Covers reports whether the profile's certified window includes date (YYYY-MM-DD).
func (p *RailCalendarProfile) Covers(date string) bool {
	return date >= p.EffectiveFrom && date <= p.EffectiveTo
}

// DecideRailDate resolves the decision from the ACTIVE profiles of a bank and currency that cover the date (and whether
// any ACTIVE profile of them exists at all): none is an unknown calendar, or a stale one when other windows exist; more
// than one is refused rather than chosen between.
func DecideRailDate(covering []RailCalendarProfile, anyActive bool, bankIdentifier, currencyCode, executionDate string, now time.Time) (RailDecision, error) {
	if _, err := ParseExecutionDate(executionDate); err != nil {
		return RailDecision{}, err
	}
	base := RailDecision{BankID: bankIdentifier, CurrencyCode: currencyCode, ExecutionDate: executionDate, EvaluatedAt: now.UTC()}
	switch {
	case len(covering) == 1:
		return EvaluateRailDate(&covering[0], executionDate, now)
	case len(covering) > 1:
		base.Reason, base.Detail = RailReasonCalendarAmbiguous, "more than one active rail calendar profile covers the date"
	case anyActive:
		base.Reason, base.Detail = RailReasonDateNotCovered, "no active rail calendar profile of this bank and currency is certified for the date"
	default:
		base.Reason, base.Detail = RailReasonCalendarUnknown, "no certified rail calendar exists for this bank and currency"
	}
	return base, nil
}
