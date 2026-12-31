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
	"filing.due":                         "com.zoikosuite.legal.filing.due",
	"filing.requirement.updated":         "com.zoikosuite.legal.filing.requirement-revised",
	"filing.submitted":                   "com.zoikosuite.legal.filing.submitted",
	"filing.confirmed":                   "com.zoikosuite.legal.filing.confirmed",
	"filing.overdue":                     "com.zoikosuite.legal.filing.overdue",
	"filing.rejected":                    "com.zoikosuite.legal.filing.rejected",
	"permit.applied":                     "com.zoikosuite.legal.license.applied",
	"permit.condition_added":             "com.zoikosuite.legal.license.condition-added",
	"permit.condition_met":               "com.zoikosuite.legal.license.condition-met",
	"permit.condition_waived":            "com.zoikosuite.legal.license.condition-waived",
	"permit.evidence_linked":             "com.zoikosuite.legal.license.evidence-linked",
	"permit.expired":                     "com.zoikosuite.legal.license.expired",
	"permit.issued":                      "com.zoikosuite.legal.license.issued",
	"permit.reinstated":                  "com.zoikosuite.legal.license.reinstated",
	"permit.renewal_applied":             "com.zoikosuite.legal.license.renewal-applied",
	"permit.renewal_due":                 "com.zoikosuite.legal.license.expiring",
	"permit.renewed":                     "com.zoikosuite.legal.license.renewed",
	"permit.revoked":                     "com.zoikosuite.legal.license.revoked",
	"permit.scope_added":                 "com.zoikosuite.legal.license.scope-added",
	"permit.scope_ended":                 "com.zoikosuite.legal.license.scope-ended",
	"permit.submitted":                   "com.zoikosuite.legal.license.submitted",
	"permit.surrendered":                 "com.zoikosuite.legal.license.surrendered",
	"permit.suspended":                   "com.zoikosuite.legal.license.suspended",
	"permit.withdrawn":                   "com.zoikosuite.legal.license.withdrawn",
	"permit.authority_conflict_raised":   "com.zoikosuite.legal.license.authority-conflict-raised",
	"permit.authority_conflict_resolved": "com.zoikosuite.legal.license.authority-conflict-resolved",
	"permit.authority_fact_recorded":     "com.zoikosuite.legal.license.authority-fact-recorded",
	"permit.change_declined":             "com.zoikosuite.legal.license.change-declined",
	"permit.change_requested":            "com.zoikosuite.legal.license.change-requested",
	"permit.corrected":                   "com.zoikosuite.legal.license.corrected",
	"permit.evidence_reviewed":           "com.zoikosuite.legal.license.evidence-reviewed",
	"permit.filing_linked":               "com.zoikosuite.legal.license.filing-linked",
	"permit.filing_unlinked":             "com.zoikosuite.legal.license.filing-unlinked",
	"permit.rejected":                    "com.zoikosuite.legal.license.rejected",
	"permit.varied":                      "com.zoikosuite.legal.license.varied",

	// Round 2 Q13 per-entity emergency containment switches.
	"containment.switch.requested": "com.zoikosuite.legal.filing-containment.requested",
	"containment.switch.engaged":   "com.zoikosuite.legal.filing-containment.engaged",
	"containment.switch.cancelled": "com.zoikosuite.legal.filing-containment.cancelled",
	"containment.switch.reviewed":  "com.zoikosuite.legal.filing-containment.reviewed",
	"containment.switch.restored":  "com.zoikosuite.legal.filing-containment.restored",
	// ZS-LEG-DEC-083 F6: an ENGAGED switch past its review deadline (alert only; the switch keeps blocking).
	"containment.switch.review_overdue": "com.zoikosuite.legal.filing-containment.review-overdue",
	// ZS-LEG-DEC-083 F6: an ENGAGED switch whose review deadline falls inside the configured window (alert only).
	"containment.switch.review_due_soon": "com.zoikosuite.legal.filing-containment.review-due-soon",

	// L21 tenant-wide emergency containment (separately governed from the per-entity switches above).
	"tenant_containment.requested":        "com.zoikosuite.legal.filing-tenant-containment.requested",
	"tenant_containment.engaged":          "com.zoikosuite.legal.filing-tenant-containment.engaged",
	"tenant_containment.cancelled":        "com.zoikosuite.legal.filing-tenant-containment.cancelled",
	"tenant_containment.reviewed":         "com.zoikosuite.legal.filing-tenant-containment.reviewed",
	"tenant_containment.restore_approved": "com.zoikosuite.legal.filing-tenant-containment.restore-approved",
	"tenant_containment.restored":         "com.zoikosuite.legal.filing-tenant-containment.restored",
	"tenant_containment.review_overdue":   "com.zoikosuite.legal.filing-tenant-containment.review-overdue",
	"tenant_containment.review_due_soon":  "com.zoikosuite.legal.filing-tenant-containment.review-due-soon",

	// Round 2 Q16 governed redrive of quarantined outbox events.
	"outbox.redrive_requested": "com.zoikosuite.legal.filing-outbox-redrive.requested",
	"outbox.redrive_executed":  "com.zoikosuite.legal.filing-outbox-redrive.executed",
	"outbox.redrive_rejected":  "com.zoikosuite.legal.filing-outbox-redrive.rejected",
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
	"filing":  {"filing_id"},
	"license": {"permit_id"},
	"filing-outbox-redrive": {"redrive_id"},
	"filing-containment":    {"switch_id"},
	"filing-tenant-containment": {"tenant_switch_id"},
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
	switch ev := legacy.(type) {
	case Event:
		facts = ev.legal
	case PermitEvent:
		facts = ev.legal
	case ContainmentEvent:
		facts = ev.legal
	}
	var legal *eventingenvelope.LegalContext
	if facts.set {
		legal = legalContext(eventingenvelope.LookupString(raw, "jurisdiction"), facts)
	}

	out, err := eventingenvelope.Beside(raw, eventingenvelope.Spec{
		Type:            canonical,
		Service:         "filing-tracker-svc",
		SchemaVersion:   SchemaVersion,
		ResidencyRegion: residencyRegion,
		Classification:  eventingenvelope.Confidential,
		AggregateType:   aggregate,
		AggregateID:     eventingenvelope.LookupString(raw, paths...),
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
