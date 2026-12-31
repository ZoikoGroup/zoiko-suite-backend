package domain

// LEG-12 register feed: register events (permits, IP, officers, matters) reach the corporate obligation calendar only
// through a configured rule AND a jurisdiction rule that jurisdiction-rules-svc certifies. Anything less leaves a
// visible outcome, never a due date ("missing or ambiguous rule or trigger blocks certified due date").

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Intake outcomes. CLOCK_STARTED is the only one that makes a clock; every other outcome is a gap the calendar shows.
const (
	FeedClockStarted       = "CLOCK_STARTED"
	FeedNoMapping          = "NO_MAPPING"              // a register event nobody has configured an obligation for
	FeedNoJurisdiction     = "NO_JURISDICTION"         // the event names no jurisdiction, so no rule can be asked
	FeedNoAnchor           = "NO_ANCHOR"               // the event carries no usable date for the rule to count from
	FeedBasisNotAuthority  = "BASIS_NOT_AUTHORITATIVE" // a date-calculated fact; authority evidence outranks it (LEG-10/11)
	FeedNoRule             = "NO_RULE"                 // jurisdiction-rules-svc holds no obligation rule for the code
	FeedRuleNotCertified   = "RULE_NOT_CERTIFIED"      // jurisdiction-rules-svc cannot answer from a verified released pack
	FeedCalculationRefused = "CALCULATION_REFUSED"     // any other refusal: unsupported, ambiguous, no calendar, invalid facts
	FeedEvaluationRefused  = "EVALUATION_REFUSED"      // the obligation or clock could not be raised (authorization, definition, entity)
	FeedSuperseded         = "SUPERSEDED"              // a NO_MAPPING row re-evaluated under rules configured later; their rows carry the outcome
)

// FeedOutcomes is the set of valid outcomes.
var FeedOutcomes = map[string]bool{
	FeedClockStarted: true, FeedNoMapping: true, FeedNoJurisdiction: true, FeedNoAnchor: true,
	FeedBasisNotAuthority: true, FeedNoRule: true, FeedRuleNotCertified: true,
	FeedCalculationRefused: true, FeedEvaluationRefused: true, FeedSuperseded: true,
}

// FeedAnchorKinds name which fact of the jurisdiction calculation the event's date is.
const (
	FeedAnchorEventDate        = "EVENT_DATE"
	FeedAnchorRegistrationDate = "REGISTRATION_DATE"
	FeedAnchorAnniversaryDate  = "ANNIVERSARY_DATE"
	FeedAnchorPeriodEnd        = "PERIOD_END"
)

// AnyJurisdiction on a rule matches the jurisdiction the event names.
const AnyJurisdiction = "*"

// NonAuthoritativeBases are event bases that are only a date calculation by the register itself. Authority or office
// evidence outranks them (LEG-10, LEG-11 "authority status evidence outranks internally calculated expiry"), so an
// event carrying one never starts a certified clock.
var NonAuthoritativeBases = map[string]bool{"DATE_ONLY": true}

// WatchedEvents are the register events that carry a date a deadline could count from. Each leaves a NO_MAPPING
// outcome when no rule is configured, so the gap is visible instead of silent. Other event types are ignored unless a
// rule names them.
var WatchedEvents = map[string]bool{
	"permit.issued": true, "permit.renewed": true, "permit.renewal_due": true, "permit.expired": true,
	"ip.registered": true, "ip.renewal_due": true, "ip.expired": true,
	"office_appointment.recorded": true, "office_appointment.term_ending": true, "office_appointment.term_expired": true,
}

// FeedRule maps one register event type (in one jurisdiction) to one jurisdiction obligation code.
type FeedRule struct {
	RuleID                 string     `json:"rule_id"`
	TenantID               string     `json:"tenant_id"`
	SourceService          string     `json:"source_service"`
	EventType              string     `json:"event_type"`
	JurisdictionCode       string     `json:"jurisdiction_code"`
	JurisdictionPath       string     `json:"jurisdiction_path,omitempty"`
	AnchorPath             string     `json:"anchor_path"`
	AnchorKind             string     `json:"anchor_kind"`
	RuleObligationCode     string     `json:"rule_obligation_code"`
	ObligationDefinitionID string     `json:"obligation_definition_id"`
	ClockClass             string     `json:"clock_class"`
	DueSoonDays            *int       `json:"due_soon_days,omitempty"`
	Reason                 string     `json:"reason"`
	CreatedBy              string     `json:"created_by"`
	CreatedAt              time.Time  `json:"created_at"`
	RetiredAt              *time.Time `json:"retired_at,omitempty"`
	RetiredBy              string     `json:"retired_by,omitempty"`
	RetireReason           string     `json:"retire_reason,omitempty"`
}

// CreateFeedRuleRequest is the body of POST /v1/register-feed/rules.
type CreateFeedRuleRequest struct {
	SourceService          string `json:"source_service"`
	EventType              string `json:"event_type"`
	JurisdictionCode       string `json:"jurisdiction_code"`
	JurisdictionPath       string `json:"jurisdiction_path"`
	AnchorPath             string `json:"anchor_path"`
	AnchorKind             string `json:"anchor_kind"`
	RuleObligationCode     string `json:"rule_obligation_code"`
	ObligationDefinitionID string `json:"obligation_definition_id"`
	ClockClass             string `json:"clock_class"`
	DueSoonDays            *int   `json:"due_soon_days"`
	Reason                 string `json:"reason"`
}

// ErrFeedRuleInvalid wraps a refusal of a feed rule.
var ErrFeedRuleInvalid = errors.New("register feed rule invalid")

// Validate returns the first problem as (field, why), or "" when the request is acceptable.
func (r *CreateFeedRuleRequest) Validate() (string, string) {
	trim := func(s *string) { *s = strings.TrimSpace(*s) }
	for _, p := range []*string{&r.SourceService, &r.EventType, &r.JurisdictionCode, &r.JurisdictionPath, &r.AnchorPath,
		&r.AnchorKind, &r.RuleObligationCode, &r.ObligationDefinitionID, &r.ClockClass, &r.Reason} {
		trim(p)
	}
	if r.JurisdictionCode == "" {
		r.JurisdictionCode = AnyJurisdiction
	}
	switch {
	case r.SourceService == "":
		return "source_service", "source_service is required (for example filing-tracker-svc)"
	case r.EventType == "":
		return "event_type", "event_type is required (for example permit.issued)"
	case r.AnchorPath == "":
		return "anchor_path", "anchor_path names the field of the event the date comes from (for example payload.asset.registered_on)"
	case r.AnchorKind != FeedAnchorEventDate && r.AnchorKind != FeedAnchorRegistrationDate &&
		r.AnchorKind != FeedAnchorAnniversaryDate && r.AnchorKind != FeedAnchorPeriodEnd:
		return "anchor_kind", "anchor_kind must be EVENT_DATE, REGISTRATION_DATE, ANNIVERSARY_DATE or PERIOD_END"
	case r.RuleObligationCode == "":
		return "rule_obligation_code", "rule_obligation_code is the code of the jurisdiction obligation rule; it is not invented here"
	case r.ObligationDefinitionID == "":
		return "obligation_definition_id", "obligation_definition_id names the catalogue definition the obligation is raised from"
	case !ClockClasses[ClockClass(r.ClockClass)]:
		return "clock_class", "clock_class must be HARD_LEGAL, REGULATORY, CONTRACTUAL, INTERNAL_SLA or ADVISORY"
	case r.DueSoonDays != nil && (*r.DueSoonDays < 0 || *r.DueSoonDays > 366):
		return "due_soon_days", "due_soon_days must be 0-366"
	case r.Reason == "":
		return "reason", "a reason is required: a rule decides which register events become legal deadlines"
	}
	return "", ""
}

// FeedIntake is the outcome of one register event against one rule.
type FeedIntake struct {
	IntakeID           string         `json:"intake_id"`
	TenantID           string         `json:"tenant_id"`
	SourceEventID      string         `json:"source_event_id"`
	SourceService      string         `json:"source_service"`
	EventType          string         `json:"event_type"`
	SourceObjectType   string         `json:"source_object_type"`
	SourceObjectID     string         `json:"source_object_id"`
	LegalEntityID      string         `json:"legal_entity_id,omitempty"`
	JurisdictionCode   string         `json:"jurisdiction_code,omitempty"`
	RuleID             string         `json:"rule_id,omitempty"`
	AnchorDate         string         `json:"anchor_date,omitempty"`
	EventBasis         string         `json:"event_basis,omitempty"`
	Outcome            string         `json:"outcome"`
	Detail             map[string]any `json:"detail"`
	CalculationOutcome string         `json:"calculation_outcome,omitempty"`
	DecisionID         string         `json:"decision_id,omitempty"`
	ObligationID       string         `json:"obligation_id,omitempty"`
	ClockID            string         `json:"clock_id,omitempty"`
	Attempts           int            `json:"attempts"`
	FirstSeenAt        time.Time      `json:"first_seen_at"`
	// Event is the source event as received and EventTime when it happened; neither is part of a list answer.
	Event       json.RawMessage `json:"-"`
	EventTime   time.Time       `json:"-"`
	EvaluatedAt time.Time       `json:"evaluated_at"`
}

// FeedIntakeFilter narrows the intake list.
type FeedIntakeFilter struct {
	LegalEntityID string
	Outcome       string
	GapsOnly      bool
	Limit         int
}

// FeedIsGap reports whether an outcome is something the calendar must show as missing: everything that is neither a
// started clock nor a row superseded by one.
func FeedIsGap(outcome string) bool { return outcome != FeedClockStarted && outcome != FeedSuperseded }

// FeedReevaluable reports whether evaluating the stored event again could change the outcome: the rule or the
// jurisdiction content may have arrived since. A missing date or jurisdiction in the event itself, or an event basis
// that is not authoritative, never changes by waiting.
func FeedReevaluable(outcome string) bool {
	switch outcome {
	case FeedNoMapping, FeedNoRule, FeedRuleNotCertified, FeedCalculationRefused, FeedEvaluationRefused:
		return true
	}
	return false
}
