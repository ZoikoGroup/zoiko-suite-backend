package events

import (
	"encoding/json"
	"fmt"
	"strings"

	eventingenvelope "zoiko.io/eventing/envelope"
)

// canonicalType maps each legacy event_type this service emits to its
// ZS-EVENT-001 section 5.1 type. The legacy name stays on the wire as
// event_type, so consumers that filter on it keep working while they move to the
// canonical type (expand / contract; see eventing README).
//
// Written as full literals on purpose: the catalogue audit in
// services/eventing/catalogue finds producers by scanning for them.
var canonicalType = map[string]string{
	"obligation.created":                          "com.zoikosuite.legal.calendar-obligation.created",
	"obligation.updated":                          "com.zoikosuite.legal.calendar-obligation.revised",
	"obligation.overdue":                          "com.zoikosuite.legal.calendar-obligation.overdue",
	"obligation.closed":                           "com.zoikosuite.legal.calendar-obligation.closed",
	"obligation.validated":                        "com.zoikosuite.legal.calendar-obligation.validated",
	"obligation.migrated":                         "com.zoikosuite.legal.calendar-obligation.migrated",
	"obligation.due_soon":                         "com.zoikosuite.legal.calendar-obligation.due-soon",
	"obligation.fulfilled":                        "com.zoikosuite.legal.calendar-obligation.fulfilled",
	"obligation.waived":                           "com.zoikosuite.legal.calendar-obligation.waived",
	"obligation.not_applicable":                   "com.zoikosuite.legal.calendar-obligation.not-applicable",
	"obligation.superseded":                       "com.zoikosuite.legal.calendar-obligation.superseded",
	"obligation.breached":                         "com.zoikosuite.legal.calendar-obligation.breached",
	"obligation.disputed":                         "com.zoikosuite.legal.calendar-obligation.disputed",
	"obligation.definition.changed":               "com.zoikosuite.legal.obligation-definition.revised",
	"obligation.entity_mapping.changed":           "com.zoikosuite.legal.obligation-entity-mapping.revised",
	"obligation.licence.evaluated":                "com.zoikosuite.legal.licence-evaluation.recorded",
	"obligation.licence_deadline.evaluated":       "com.zoikosuite.legal.licence-deadline-evaluation.recorded",
	"obligation.licence_deadline.action_required": "com.zoikosuite.legal.licence-deadline-action.required",
	"obligation.escalated":                        "com.zoikosuite.legal.calendar-obligation.escalated",
	"obligation.clock.started":                    "com.zoikosuite.legal.obligation-clock.started",
	"obligation.clock.activated":                  "com.zoikosuite.legal.obligation-clock.activated",
	"obligation.clock.due_soon":                   "com.zoikosuite.legal.obligation-clock.due-soon",
	"obligation.clock.due":                        "com.zoikosuite.legal.obligation-clock.due",
	"obligation.clock.overdue":                    "com.zoikosuite.legal.obligation-clock.overdue",
	"obligation.clock.fulfilled":                  "com.zoikosuite.legal.obligation-clock.fulfilled",
	"obligation.clock.waived":                     "com.zoikosuite.legal.obligation-clock.waived",
	"obligation.clock.not_applicable":             "com.zoikosuite.legal.obligation-clock.not-applicable",
	"obligation.clock.superseded":                 "com.zoikosuite.legal.obligation-clock.superseded",
	"outbox.redrive_requested":                    "com.zoikosuite.legal.obligations-outbox-redrive.requested",
	"outbox.redrive_executed":                     "com.zoikosuite.legal.obligations-outbox-redrive.executed",
	"outbox.redrive_rejected":                     "com.zoikosuite.legal.obligations-outbox-redrive.rejected",
}

// CanonicalType returns the ZS-EVENT-001 type for one of this service's event names.
func CanonicalType(legacy string) (string, bool) {
	t, ok := canonicalType[legacy]
	return t, ok
}

// SchemaVersion is the payload contract version of every event this service emits.
const SchemaVersion = "1.0.0"

// aggregateIDPaths says where the legacy envelope holds the id of the aggregate
// a canonical type names, when that is not its usual id member.
var aggregateIDPaths = map[string][]string{
	"calendar-obligation":         {"payload.obligation_id"},
	"obligation-clock":            {"payload.clock_id"},
	"obligation-definition":       {"payload.obligation_definition_id"},
	"obligation-entity-mapping":   {"payload.mapping_id"},
	"licence-evaluation":          {"payload.evaluation_id"},
	"licence-deadline-evaluation": {"payload.evaluation_id"},
	"licence-deadline-action":     {"payload.evaluation_id"},
	"obligations-outbox-redrive":   {"payload.redrive_id"},
}

var residencyRegion string

// SetResidencyRegion sets the residency region stamped on every event
// (ZS-EVENT-001 section 4, config EVENT_RESIDENCY_REGION). It must be called
// before the service writes an event: without it BuildEnvelope refuses.
func SetResidencyRegion(region string) { residencyRegion = region }

// BuildEnvelope renders one legacy envelope beside its ZS-EVENT-001 envelope:
// every legacy member is kept as it is and the canonical attributes are added.
func BuildEnvelope(legacy any) (json.RawMessage, error) {
	raw, err := json.Marshal(legacy)
	if err != nil {
		return nil, fmt.Errorf("events: marshal legacy envelope: %w", err)
	}
	name := eventingenvelope.LookupString(raw, "event_type")
	canonical, known := CanonicalType(name)
	if !known {
		return nil, fmt.Errorf("events: unknown event type %q", name)
	}
	// com.zoikosuite.<domain>.<aggregate>.<fact>
	aggregate := strings.Split(canonical, ".")[3]
	paths := aggregateIDPaths[aggregate]
	var facts LegalFacts
	if l, ok := legacy.(legalLegacy); ok {
		facts = l.facts
	}
	raw = withCausation(raw)
	subjectID := eventingenvelope.LookupString(raw, paths...)
	legal, effectiveAt := legalContext(raw, name, subjectID, facts)

	region := residencyRegion
	// A clock event already names the authoritative region of its data.
	if r := strings.ToLower(eventingenvelope.LookupString(raw, "residency_region")); r != "" {
		region = r
	}
	out, err := eventingenvelope.Beside(raw, eventingenvelope.Spec{
		Type:            canonical,
		Service:         "obligations-svc",
		SchemaVersion:   SchemaVersion,
		ResidencyRegion: region,
		Classification:  eventingenvelope.Confidential,
		AggregateType:   aggregate,
		AggregateID:     subjectID,
		EffectiveAt:     effectiveAt,
		Legal:           legal,
	})
	if err != nil {
		return nil, fmt.Errorf("events: build envelope for %s: %w", name, err)
	}
	return out, nil
}

// Canonical is the value to marshal where legacy was marshalled before: it
// renders as BuildEnvelope(legacy), and a failure surfaces as the marshal error.
func Canonical(legacy any) json.Marshaler { return besideLegacy{legacy} }

type besideLegacy struct{ legacy any }

func (b besideLegacy) MarshalJSON() ([]byte, error) { return BuildEnvelope(b.legacy) }
