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
	"esignature.envelope.created":             "com.zoikosuite.legal.signature-envelope.created",
	"esignature.envelope.sent":                "com.zoikosuite.legal.signature-envelope.sent",
	"esignature.envelope.amended":             "com.zoikosuite.legal.signature-envelope.amended",
	"esignature.envelope.invalidated":         "com.zoikosuite.legal.signature-envelope.invalidated",
	"esignature.envelope.unknown_resolved":    "com.zoikosuite.legal.signature-envelope.unknown-resolved",
	"esignature.signature.completed":          "com.zoikosuite.legal.signature.completed",
	"esignature.signature.declined":           "com.zoikosuite.legal.signature.declined",
	"esignature.signature.outcome_unknown":    "com.zoikosuite.legal.signature.outcome-unknown",
	"esignature.artifact.verified":            "com.zoikosuite.legal.signed-artifact.verified",
	"esignature.artifact.verification_failed": "com.zoikosuite.legal.signed-artifact.verification-failed",
	"esignature.envelope.SENT":                "com.zoikosuite.legal.signature-envelope.sent",
	"esignature.envelope.DELIVERED":           "com.zoikosuite.legal.signature-envelope.delivered",
	"esignature.envelope.SIGNED":              "com.zoikosuite.legal.signature-envelope.signed",
	"esignature.envelope.VOIDED":              "com.zoikosuite.legal.signature-envelope.voided",
	"esignature.envelope.DECLINED":            "com.zoikosuite.legal.signature-envelope.declined",
	"esignature.envelope.EXPIRED":             "com.zoikosuite.legal.signature-envelope.expired",
	"esignature.envelope.PENDING_UNKNOWN":     "com.zoikosuite.legal.signature-envelope.outcome-unknown",
	"esignature.envelope.PENDING":             "com.zoikosuite.legal.signature-envelope.reverted-to-pending",

	// Round 2 S7 governed redrive of quarantined outbox events.
	"outbox.redrive_requested": "com.zoikosuite.legal.esignature-outbox-redrive.requested",
	"outbox.redrive_executed":  "com.zoikosuite.legal.esignature-outbox-redrive.executed",
	"outbox.redrive_rejected":  "com.zoikosuite.legal.esignature-outbox-redrive.rejected",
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
	"signature-envelope": {"aggregate_id"},
	"signature":          {"payload.participant_id", "aggregate_id"},
	"signed-artifact":    {"payload.artifact_id", "aggregate_id"},
	"esignature-outbox-redrive": {"redrive_id"},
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
		Service:         "esignature-integration-svc",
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
