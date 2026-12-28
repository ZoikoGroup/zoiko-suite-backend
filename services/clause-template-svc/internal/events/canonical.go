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
	"clause.created":                    "com.zoikosuite.legal.clause.created",
	"clause.updated":                    "com.zoikosuite.legal.clause.draft-revised",
	"clause.submitted_for_legal_review": "com.zoikosuite.legal.clause.submitted-for-legal-review",
	"clause.version_approved":           "com.zoikosuite.legal.clause.version-approved",
	"clause.version_created":            "com.zoikosuite.legal.clause.version-created",
	"clause.activated":                  "com.zoikosuite.legal.clause.activated",
	"clause.retired":                    "com.zoikosuite.legal.clause.retired",
	"clause.superseded":                 "com.zoikosuite.legal.clause.superseded",
	"clause.metadata_updated":           "com.zoikosuite.legal.clause.metadata-revised",
	"template.created":                  "com.zoikosuite.legal.template.created",
	"template.updated":                  "com.zoikosuite.legal.template.draft-revised",
	"template.approved":                 "com.zoikosuite.legal.template.approved",
	"template.archived":                 "com.zoikosuite.legal.template.archived",
	"deviation_rule.created":            "com.zoikosuite.legal.deviation-rule.created",
	"deviation_rule.changed":            "com.zoikosuite.legal.deviation-rule.decided",

	// Round 2 Q16 governed redrive of quarantined outbox events.
	"outbox.redrive_requested": "com.zoikosuite.legal.clause-outbox-redrive.requested",
	"outbox.redrive_executed":  "com.zoikosuite.legal.clause-outbox-redrive.executed",
	"outbox.redrive_rejected":  "com.zoikosuite.legal.clause-outbox-redrive.rejected",
}

// CanonicalType returns the ZS-EVENT-001 type for one of this service's event names.
func CanonicalType(legacy string) (string, bool) {
	t, ok := canonicalType[legacy]
	return t, ok
}

// SchemaVersion is the payload contract version of every event this service emits.
const SchemaVersion = "1.0.0"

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
	paths := []string{"entity_id"}
	var facts legalFacts
	switch ev := legacy.(type) {
	case Event:
		facts = ev.legal
	case *Event:
		facts = ev.legal
	}
	subjectID := eventingenvelope.LookupString(raw, paths...)
	legal, effectiveAt := legalContext(raw, name, subjectID, facts)

	out, err := eventingenvelope.Beside(raw, eventingenvelope.Spec{
		Type:            canonical,
		Service:         "clause-template-svc",
		SchemaVersion:   SchemaVersion,
		ResidencyRegion: residencyRegion,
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
