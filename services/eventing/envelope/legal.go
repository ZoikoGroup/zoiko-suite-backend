package envelope

import (
	"encoding/json"
	"strings"
)

// Legal-event context (directive ZS-LEG-DEC-083 item A10).
//
// These are OPTIONAL additive extension attributes. A producer that does not set Spec.Legal renders byte-for-byte the
// envelope it rendered before, so every existing consumer is unaffected. None of them reuses an existing attribute
// name: in particular the aggregate's row version travels as aggregaterowversion, NOT as aggregateversion, because
// the inbox treats aggregateversion as a strictly increasing per-aggregate sequence (and refuses it without an
// aggregateid, which Beside deliberately removes).
//
// Every "state" attribute is a typed value. Where the producer has no source for a value it says so
// (UNKNOWN / NOT_APPLICABLE / NOT_CONFIGURED / NOT_CHECKED); it never invents a timestamp, a jurisdiction, a profile
// version or an evidence reference.

// Typed states for effectiveatstate, jurisdictionstate and profilestate.
const (
	StateKnown         = "KNOWN"          // the value attribute is present
	StateUnknown       = "UNKNOWN"        // effectiveatstate only: the effective time is not known (non-certifying events only)
	StateNotApplicable = "NOT_APPLICABLE" // the concept does not apply to this event
	StateNotConfigured = "NOT_CONFIGURED" // the service has no source for it
)

// Typed states for evidencestate.
const (
	EvidenceReferenced     = "REFERENCED"      // evidenceref is present
	EvidenceNonEvidentiary = "NON_EVIDENTIARY" // nonevidentiaryreason says why
	EvidenceNotChecked     = "NOT_CHECKED"     // the producer did not determine it
)

// LegalContext carries the A10 attributes a legal producer can state.
type LegalContext struct {
	// AggregateRowVersion is the row version of the aggregate the event describes, after the change.
	AggregateRowVersion *int64

	// EffectiveAtState is KNOWN (Spec.EffectiveAt is set) or UNKNOWN (it is not). Empty: not stated.
	EffectiveAtState string
	// JurisdictionState is KNOWN (Spec.Jurisdiction is set), NOT_APPLICABLE or NOT_CONFIGURED. Empty: not stated.
	JurisdictionState string

	// ProfileVersion and PackVersion are the jurisdiction profile / rule pack versions in force.
	ProfileVersion string
	PackVersion    string
	// ProfileState is KNOWN (ProfileVersion or PackVersion set), NOT_APPLICABLE or NOT_CONFIGURED. Empty: not stated.
	ProfileState string

	// EvidenceRef, EvidenceState and NonEvidentiaryReason: see the Evidence* constants.
	EvidenceRef          string
	EvidenceState        string
	NonEvidentiaryReason string
}

func (c *LegalContext) validate(s Spec) error {
	switch c.EffectiveAtState {
	case "":
	case StateKnown:
		if s.EffectiveAt == nil {
			return invalid("effectiveatstate KNOWN needs an effective time")
		}
	case StateUnknown:
		if s.EffectiveAt != nil {
			return invalid("effectiveatstate UNKNOWN contradicts an effective time")
		}
	default:
		return invalid("effectiveatstate %q must be KNOWN or UNKNOWN", c.EffectiveAtState)
	}
	switch c.JurisdictionState {
	case "":
	case StateKnown:
		if strings.TrimSpace(s.Jurisdiction) == "" {
			return invalid("jurisdictionstate KNOWN needs a jurisdiction")
		}
	case StateNotApplicable, StateNotConfigured:
		if s.Jurisdiction != "" {
			return invalid("jurisdictionstate %s contradicts a jurisdiction", c.JurisdictionState)
		}
	default:
		return invalid("jurisdictionstate %q must be KNOWN, NOT_APPLICABLE or NOT_CONFIGURED", c.JurisdictionState)
	}
	switch c.ProfileState {
	case "":
	case StateKnown:
		if c.ProfileVersion == "" && c.PackVersion == "" {
			return invalid("profilestate KNOWN needs a profile or pack version")
		}
	case StateNotApplicable, StateNotConfigured:
		if c.ProfileVersion != "" || c.PackVersion != "" {
			return invalid("profilestate %s contradicts a profile or pack version", c.ProfileState)
		}
	default:
		return invalid("profilestate %q must be KNOWN, NOT_APPLICABLE or NOT_CONFIGURED", c.ProfileState)
	}
	switch c.EvidenceState {
	case "":
	case EvidenceReferenced:
		if c.EvidenceRef == "" {
			return invalid("evidencestate REFERENCED needs an evidence reference")
		}
	case EvidenceNonEvidentiary:
		if c.NonEvidentiaryReason == "" {
			return invalid("evidencestate NON_EVIDENTIARY needs a reason")
		}
	case EvidenceNotChecked:
		if c.EvidenceRef != "" {
			return invalid("evidencestate NOT_CHECKED contradicts an evidence reference")
		}
	default:
		return invalid("evidencestate %q must be REFERENCED, NON_EVIDENTIARY or NOT_CHECKED", c.EvidenceState)
	}
	if c.AggregateRowVersion != nil {
		if s.AggregateID == "" {
			return invalid("aggregaterowversion given without an aggregate")
		}
		if *c.AggregateRowVersion < 0 {
			return invalid("aggregaterowversion must not be negative")
		}
	}
	return nil
}

// legalWire is the optional member block. Every member is omitempty, so an envelope with no LegalContext marshals
// exactly as before.
type legalWire struct {
	AggregateRowVersion  *int64 `json:"aggregaterowversion,omitempty"`
	EffectiveAtState     string `json:"effectiveatstate,omitempty"`
	JurisdictionState    string `json:"jurisdictionstate,omitempty"`
	ProfileVersion       string `json:"profileversion,omitempty"`
	PackVersion          string `json:"packversion,omitempty"`
	ProfileState         string `json:"profilestate,omitempty"`
	EvidenceRef          string `json:"evidenceref,omitempty"`
	EvidenceState        string `json:"evidencestate,omitempty"`
	NonEvidentiaryReason string `json:"nonevidentiaryreason,omitempty"`
}

// LegalValidation is the outcome of ValidateLegal.
type LegalValidation struct {
	// Missing are A10 attributes that are absent with no typed explanation: the event is malformed.
	Missing []string
	// Gaps are attributes carried as an explicit typed "no source" value (UNKNOWN, NOT_CONFIGURED, NOT_CHECKED).
	// They are honest, not malformed, and are reported so the missing sources stay visible.
	Gaps []string
}

// OK reports whether nothing is missing.
func (v LegalValidation) OK() bool { return len(v.Missing) == 0 }

// LegalOptions tune ValidateLegal.
type LegalOptions struct {
	// Certifying marks an event that certifies a legal fact: its effective time may not be UNKNOWN.
	Certifying bool
}

// ValidateLegal checks a rendered envelope against the A10 payload rule and says what is missing. It reads the
// envelope as consumers see it. It never modifies it and never fills anything in.
func ValidateLegal(rendered []byte, opt LegalOptions) LegalValidation {
	var m map[string]json.RawMessage
	var v LegalValidation
	if err := json.Unmarshal(rendered, &m); err != nil {
		v.Missing = append(v.Missing, "envelope is not a JSON object")
		return v
	}
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(m[k], &s)
		return s
	}
	need := func(k string) {
		if strings.TrimSpace(str(k)) == "" {
			v.Missing = append(v.Missing, k)
		}
	}
	for _, k := range []string{"id", "type", "source", "time", "schemaversion", "tenantid", "legalentityid", "subject", "correlationid", "causationid"} {
		need(k)
	}
	if _, ok := m["aggregaterowversion"]; !ok {
		v.Missing = append(v.Missing, "aggregaterowversion")
	}
	if str("actorid") == "" && str("source") == "" {
		v.Missing = append(v.Missing, "actorid")
	}

	// effective time
	switch {
	case str("effectiveat") != "":
	case str("effectiveatstate") == StateUnknown && !opt.Certifying:
		v.Gaps = append(v.Gaps, "effectiveat UNKNOWN")
	case str("effectiveatstate") == StateUnknown:
		v.Missing = append(v.Missing, "effectiveat (UNKNOWN is not allowed on a certifying event)")
	default:
		v.Missing = append(v.Missing, "effectiveat")
	}
	// jurisdiction
	switch {
	case str("jurisdiction") != "":
	case str("jurisdictionstate") == StateNotApplicable:
	case str("jurisdictionstate") == StateNotConfigured:
		v.Gaps = append(v.Gaps, "jurisdiction NOT_CONFIGURED")
	default:
		v.Missing = append(v.Missing, "jurisdiction")
	}
	// profile / pack
	switch {
	case str("profileversion") != "" || str("packversion") != "":
	case str("profilestate") == StateNotApplicable:
	case str("profilestate") == StateNotConfigured:
		v.Gaps = append(v.Gaps, "profileversion NOT_CONFIGURED")
	default:
		v.Missing = append(v.Missing, "profileversion")
	}
	// evidence
	switch {
	case str("evidenceref") != "":
	case str("evidencestate") == EvidenceNonEvidentiary && str("nonevidentiaryreason") != "":
	case str("evidencestate") == EvidenceNotChecked:
		v.Gaps = append(v.Gaps, "evidence NOT_CHECKED")
	default:
		v.Missing = append(v.Missing, "evidenceref")
	}
	return v
}
