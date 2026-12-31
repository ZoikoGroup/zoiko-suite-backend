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
	"obligation.created":           "com.zoikosuite.legal.obligation.created",
	"obligation.due":               "com.zoikosuite.legal.obligation.due",
	"obligation.satisfied":         "com.zoikosuite.legal.obligation.satisfied",
	"obligation.breached":          "com.zoikosuite.legal.obligation.breached",
	"obligation.activated":         "com.zoikosuite.legal.obligation.activated",
	"obligation.disputed":          "com.zoikosuite.legal.obligation.disputed",
	"obligation.superseded":        "com.zoikosuite.legal.obligation.superseded",
	"obligation.validated":         "com.zoikosuite.legal.obligation.validated",
	"obligation.waived":            "com.zoikosuite.legal.obligation.waived",
	"obligation.updated":           "com.zoikosuite.legal.obligation.revised",
	"obligation.in_progress":       "com.zoikosuite.legal.obligation.work-started",
	"obligation.evidence_recorded": "com.zoikosuite.legal.obligation.evidence-recorded",

	// The dispute resolution path (migration 000007): a dispute is its own aggregate, distinct from the obligation.
	"obligation.dispute_raised":         "com.zoikosuite.legal.obligation-dispute.raised",
	"obligation.dispute_review_started": "com.zoikosuite.legal.obligation-dispute.review-started",
	"obligation.dispute_escalated":      "com.zoikosuite.legal.obligation-dispute.escalated",
	"obligation.dispute_resolved":       "com.zoikosuite.legal.obligation-dispute.resolved",
	"obligation.dispute_withdrawn":      "com.zoikosuite.legal.obligation-dispute.withdrawn",
	"obligation.dispute_deadline_overridden": "com.zoikosuite.legal.obligation-dispute.deadline-overridden",
	"obligation.dispute_reconciled":          "com.zoikosuite.legal.obligation-dispute.reconciled",
	"obligation.dispute_successor_recorded":  "com.zoikosuite.legal.obligation-dispute.successor-recorded",

	// Directive ZS-LEG-DEC-083 (migration 000017): controlled expedited escalation (D4), withdrawal review (B9), remedy fulfilment (D5).
	"obligation.dispute_escalated_urgent":            "com.zoikosuite.legal.obligation-dispute.escalated-urgent",
	"obligation.dispute_withdrawal_review_requested": "com.zoikosuite.legal.obligation-dispute.withdrawal-review-requested",
	"obligation.dispute_withdrawal_review_approved":  "com.zoikosuite.legal.obligation-dispute.withdrawal-review-approved",
	"obligation.dispute_withdrawal_review_declined":  "com.zoikosuite.legal.obligation-dispute.withdrawal-review-declined",
	"obligation.dispute_remedy_fulfilment_recorded":  "com.zoikosuite.legal.obligation-dispute.remedy-fulfilment-recorded",
	// Q6 (migration 000018): a pending withdrawal review is voided when its dispute case is resolved.
	"obligation.dispute_withdrawal_review_voided": "com.zoikosuite.legal.obligation-dispute.withdrawal-review-voided",

	// Supervised reconciliation of quarantined cases (migration 000012).
	"obligation.dispute_quarantine_reconciliation_proposed": "com.zoikosuite.legal.obligation-dispute.quarantine-reconciliation-proposed",
	"obligation.dispute_quarantine_reconciliation_approved": "com.zoikosuite.legal.obligation-dispute.quarantine-reconciliation-approved",
	"obligation.dispute_quarantine_reconciliation_rejected": "com.zoikosuite.legal.obligation-dispute.quarantine-reconciliation-rejected",

	// Round 2 Q13 emergency containment of dispute finalization.
	"containment.switch.requested": "com.zoikosuite.legal.dispute-containment-switch.requested",
	"containment.switch.engaged":   "com.zoikosuite.legal.dispute-containment-switch.engaged",
	"containment.switch.cancelled": "com.zoikosuite.legal.dispute-containment-switch.cancelled",
	"containment.switch.reviewed":  "com.zoikosuite.legal.dispute-containment-switch.reviewed",
	"containment.switch.restored":  "com.zoikosuite.legal.dispute-containment-switch.restored",
	"containment.switch.review_overdue": "com.zoikosuite.legal.dispute-containment-switch.review-overdue",
	"containment.switch.review_due_soon": "com.zoikosuite.legal.dispute-containment-switch.review-due-soon",

	// L21 tenant-wide emergency containment (separately governed from the per-entity switches above).
	"tenant_containment.requested":        "com.zoikosuite.legal.obligation-tenant-containment.requested",
	"tenant_containment.engaged":          "com.zoikosuite.legal.obligation-tenant-containment.engaged",
	"tenant_containment.cancelled":        "com.zoikosuite.legal.obligation-tenant-containment.cancelled",
	"tenant_containment.reviewed":         "com.zoikosuite.legal.obligation-tenant-containment.reviewed",
	"tenant_containment.restore_approved": "com.zoikosuite.legal.obligation-tenant-containment.restore-approved",
	"tenant_containment.restored":         "com.zoikosuite.legal.obligation-tenant-containment.restored",
	"tenant_containment.review_overdue":   "com.zoikosuite.legal.obligation-tenant-containment.review-overdue",
	"tenant_containment.review_due_soon":  "com.zoikosuite.legal.obligation-tenant-containment.review-due-soon",

	// Round 2 Q16 governed redrive of quarantined outbox events.
	"outbox.redrive_requested": "com.zoikosuite.legal.obligation-outbox-redrive.requested",
	"outbox.redrive_executed":  "com.zoikosuite.legal.obligation-outbox-redrive.executed",
	"outbox.redrive_rejected":  "com.zoikosuite.legal.obligation-outbox-redrive.rejected",
}

// CanonicalType returns the ZS-EVENT-001 type for one of this service's event names.
func CanonicalType(legacy string) (string, bool) {
	t, ok := canonicalType[legacy]
	return t, ok
}

// SchemaVersion is the payload contract version of every event this service emits.
const SchemaVersion = "1.0.0"

// aggregateIDPaths says where the legacy envelope holds the id of the aggregate a canonical type names, when that is
// not obligation_id.
var aggregateIDPaths = map[string][]string{
	"dispute-containment-switch": {"payload.switch_id"},
	"obligation-tenant-containment": {"payload.tenant_switch_id"},
	"obligation-outbox-redrive": {"redrive_id"},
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
	paths := []string{"obligation_id"}
	if p, ok := aggregateIDPaths[aggregate]; ok {
		paths = p
	}
	var facts legalFacts
	switch ev := legacy.(type) {
	case Event:
		facts = ev.legal
	case *Event:
		facts = ev.legal
	}
	legal, effectiveAt := legalContext(raw, name, facts)

	out, err := eventingenvelope.Beside(raw, eventingenvelope.Spec{
		Type:            canonical,
		Service:         "obligation-tracking-svc",
		SchemaVersion:   SchemaVersion,
		ResidencyRegion: residencyRegion,
		Classification:  eventingenvelope.Confidential,
		AggregateType:   aggregate,
		AggregateID:     eventingenvelope.LookupString(raw, paths...),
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
