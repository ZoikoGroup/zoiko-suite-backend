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
	"contract.created":                 "com.zoikosuite.legal.contract.drafted",
	"contract.approved":                "com.zoikosuite.legal.contract.approved",
	"contract.executed":                "com.zoikosuite.legal.contract.executed",
	"contract.amended":                 "com.zoikosuite.legal.contract.amended",
	"contract.renewed":                 "com.zoikosuite.legal.contract.renewed",
	"contract.terminated":              "com.zoikosuite.legal.contract.terminated",
	"contract.updated":                 "com.zoikosuite.legal.contract.draft-revised",
	"contract.submitted_for_review":    "com.zoikosuite.legal.contract.submitted-for-review",
	"contract.sent_for_signature":      "com.zoikosuite.legal.contract.sent-for-signature",
	"contract.expired":                 "com.zoikosuite.legal.contract.expired",
	"contract.renewal_notice_due":        "com.zoikosuite.legal.contract.renewal-notice-issued",
	"contract.approval_invalidated":    "com.zoikosuite.legal.contract.approval-invalidated",
	"contract.archived":                "com.zoikosuite.legal.contract.archived",
	"contract.novated":                 "com.zoikosuite.legal.contract.novated",
	"contract.party_added":             "com.zoikosuite.legal.contract.party-added",
	"contract.party_ended":             "com.zoikosuite.legal.contract.party-ended",
	"contract.review_requested":        "com.zoikosuite.legal.contract.review-requested",
	"contract.review_decided":          "com.zoikosuite.legal.contract.review-decided",
	"contract.clause_linked":           "com.zoikosuite.legal.contract.clause-linked",
	"contract.clause_removed":          "com.zoikosuite.legal.contract.clause-removed",
	"contract.deviation.raised":        "com.zoikosuite.legal.contract-deviation.raised",
	"contract.deviation.cleared":       "com.zoikosuite.legal.contract-deviation.cleared",
	"contract.deviation.rejected":      "com.zoikosuite.legal.contract-deviation.rejected",
	"contract.deviation.withdrawn":     "com.zoikosuite.legal.contract-deviation.withdrawn",
	"contract.variation.proposed":      "com.zoikosuite.legal.contract-variation.proposed",
	"contract.variation.approved":      "com.zoikosuite.legal.contract-variation.approved",
	"contract.variation.rejected":      "com.zoikosuite.legal.contract-variation.rejected",
	"contract.variation.withdrawn":     "com.zoikosuite.legal.contract-variation.withdrawn",
	"contract.variation.applied":       "com.zoikosuite.legal.contract-variation.applied",
	"contract.execution_policy.drafted":   "com.zoikosuite.legal.contract-execution-policy.drafted",
	"contract.execution_policy.approved":  "com.zoikosuite.legal.contract-execution-policy.approved",
	"contract.execution_policy.retired":   "com.zoikosuite.legal.contract-execution-policy.retired",
	"contract.signing_authority_profile.drafted":  "com.zoikosuite.legal.contract-signing-authority-profile.drafted",
	"contract.signing_authority_profile.approved": "com.zoikosuite.legal.contract-signing-authority-profile.approved",
	"contract.signing_authority_profile.retired":  "com.zoikosuite.legal.contract-signing-authority-profile.retired",
	"contract.execution_evidence.submitted": "com.zoikosuite.legal.contract-execution-evidence.submitted",
	"contract.execution_evidence.accepted":  "com.zoikosuite.legal.contract-execution-evidence.accepted",
	"contract.execution_evidence.rejected":  "com.zoikosuite.legal.contract-execution-evidence.rejected",
	"containment.switch.requested":          "com.zoikosuite.legal.contract-containment-switch.requested",
	"containment.switch.engaged":            "com.zoikosuite.legal.contract-containment-switch.engaged",
	"containment.switch.cancelled":          "com.zoikosuite.legal.contract-containment-switch.cancelled",
	"containment.switch.reviewed":           "com.zoikosuite.legal.contract-containment-switch.reviewed",
	"containment.switch.restored":           "com.zoikosuite.legal.contract-containment-switch.restored",
	// ZS-LEG-DEC-083 F6: an ENGAGED switch past its review deadline is announced once; it is never released.
	"containment.switch.review_overdue":     "com.zoikosuite.legal.contract-containment-switch.review-overdue",
	// F6: an ENGAGED switch whose review deadline falls inside the alert window is announced once; it is never released.
	"containment.switch.review_due_soon":    "com.zoikosuite.legal.contract-containment-switch.review-due-soon",

	// L21 tenant-wide emergency containment (separately governed from the per-entity switches above).
	"tenant_containment.requested":        "com.zoikosuite.legal.contract-tenant-containment.requested",
	"tenant_containment.engaged":          "com.zoikosuite.legal.contract-tenant-containment.engaged",
	"tenant_containment.cancelled":        "com.zoikosuite.legal.contract-tenant-containment.cancelled",
	"tenant_containment.reviewed":         "com.zoikosuite.legal.contract-tenant-containment.reviewed",
	"tenant_containment.restore_approved": "com.zoikosuite.legal.contract-tenant-containment.restore-approved",
	"tenant_containment.restored":         "com.zoikosuite.legal.contract-tenant-containment.restored",
	"tenant_containment.review_overdue":   "com.zoikosuite.legal.contract-tenant-containment.review-overdue",
	"tenant_containment.review_due_soon":  "com.zoikosuite.legal.contract-tenant-containment.review-due-soon",
	"ip.abandoned":                     "com.zoikosuite.legal.ip-registration.abandoned",
	"ip.asset_added":                   "com.zoikosuite.legal.ip-registration.asset-added",
	"ip.assigned_out":                  "com.zoikosuite.legal.ip-registration.assigned-out",
	"ip.backfilled":                   "com.zoikosuite.legal.ip-registration.backfilled",
	"ip.cancelled":                     "com.zoikosuite.legal.ip-registration.cancelled",
	"ip.class_added":                   "com.zoikosuite.legal.ip-registration.class-added",
	"ip.class_withdrawn":               "com.zoikosuite.legal.ip-registration.class-withdrawn",
	"ip.deadline_added":                "com.zoikosuite.legal.ip-registration.deadline-added",
	"ip.deadline_completed":            "com.zoikosuite.legal.ip-registration.deadline-completed",
	"ip.encumbrance_added":             "com.zoikosuite.legal.ip-registration.encumbrance-added",
	"ip.encumbrance_released":          "com.zoikosuite.legal.ip-registration.encumbrance-released",
	"ip.encumbrance_review_flagged":     "com.zoikosuite.legal.ip-registration.encumbrance-review-flagged",
	"ip.evidence_linked":               "com.zoikosuite.legal.ip-registration.evidence-linked",
	"ip.expired":                       "com.zoikosuite.legal.ip-registration.expired",
	"ip.fee_added":                     "com.zoikosuite.legal.ip-registration.fee-added",
	"ip.fee_paid":                      "com.zoikosuite.legal.ip-registration.fee-paid",
	"ip.fee_waived":                    "com.zoikosuite.legal.ip-registration.fee-waived",
	"ip.licence_added":                 "com.zoikosuite.legal.ip-registration.licence-added",
	"ip.licence_terminated":            "com.zoikosuite.legal.ip-registration.licence-terminated",
	"ip.owner_changed":                 "com.zoikosuite.legal.ip-registration.owner-changed",
	"ip.priority_recorded":             "com.zoikosuite.legal.ip-registration.priority-recorded",
	"ip.registered":                    "com.zoikosuite.legal.ip-registration.registered",
	"ip.renewal_due":                   "com.zoikosuite.legal.ip-registration.renewal-due",
	"ip.review_completed":              "com.zoikosuite.legal.ip-registration.review-completed",
	"ip.review_due":                    "com.zoikosuite.legal.ip-registration.review-reminder-issued",
	"ip.review_risk_tier_set":          "com.zoikosuite.legal.ip-registration.review-risk-tier-set",
	"ip.review_schedule_changed":       "com.zoikosuite.legal.ip-registration.review-schedule-changed",
	"ip.review_policy.drafted":         "com.zoikosuite.legal.ip-review-policy.drafted",
	"ip.review_policy.approved":        "com.zoikosuite.legal.ip-review-policy.approved",
	"ip.review_policy.retired":         "com.zoikosuite.legal.ip-review-policy.retired",
	"ip.review_policy.retirement_blocked": "com.zoikosuite.legal.ip-review-policy.retirement-blocked",
	"ip.review_required":               "com.zoikosuite.legal.ip-registration.review-required",
	"ip.review_pack_constraint.drafted":   "com.zoikosuite.legal.ip-review-pack-constraint.drafted",
	"ip.review_pack_constraint.certified": "com.zoikosuite.legal.ip-review-pack-constraint.certified",
	"ip.review_pack_constraint.retired":   "com.zoikosuite.legal.ip-review-pack-constraint.retired",
	"contract.historical_evidence.intaken":  "com.zoikosuite.legal.contract-historical-evidence.intaken",
	"contract.historical_evidence.reviewed": "com.zoikosuite.legal.contract-historical-evidence.reviewed",
	"ip.territory_added":               "com.zoikosuite.legal.ip-registration.territory-added",
	"ip.territory_review_flagged":      "com.zoikosuite.legal.ip-registration.territory-review-flagged",
	"ip.territory_status_recorded":     "com.zoikosuite.legal.ip-registration.territory-status-recorded",
	"matter.access_granted":            "com.zoikosuite.legal.matter.access-granted",
	"matter.access_revoked":            "com.zoikosuite.legal.matter.access-revoked",
	"matter.archived":                  "com.zoikosuite.legal.matter.archived",
	"matter.closed":                    "com.zoikosuite.legal.matter.closed",
	"matter.counsel_assigned":          "com.zoikosuite.legal.matter.counsel-assigned",
	"matter.deadline_added":            "com.zoikosuite.legal.matter.deadline-added",
	"matter.deadline_completed":        "com.zoikosuite.legal.matter.deadline-completed",
	"matter.evidence_linked":           "com.zoikosuite.legal.matter.evidence-linked",
	"matter.hold_request_failed":       "com.zoikosuite.legal.matter.hold-request-failed",
	"matter.hold_requested":            "com.zoikosuite.legal.matter.hold-requested",
	"matter.intake_accepted":           "com.zoikosuite.legal.matter.intake-accepted",
	"matter.intake_declined":           "com.zoikosuite.legal.matter.intake-declined",
	"matter.issue_added":               "com.zoikosuite.legal.matter.issue-added",
	"matter.opened":                    "com.zoikosuite.legal.matter.opened",
	"matter.paused":                    "com.zoikosuite.legal.matter.paused",
	"matter.privilege_class_changed":   "com.zoikosuite.legal.matter.privilege-class-changed",
	"matter.reopened":                  "com.zoikosuite.legal.matter.reopened",
	"matter.resumed":                   "com.zoikosuite.legal.matter.resumed",
	"matter.settlement_recorded":       "com.zoikosuite.legal.matter.settlement-recorded",
	"matter.unarchived":                "com.zoikosuite.legal.matter.unarchived",
	"matter.party_added":               "com.zoikosuite.legal.matter.party-added",
	"matter.party_ended":               "com.zoikosuite.legal.matter.party-ended",
	"matter.workstream_added":          "com.zoikosuite.legal.matter.workstream-added",
	"matter.workstream_status_changed": "com.zoikosuite.legal.matter.workstream-status-revised",
	"matter.workstream_note_added":     "com.zoikosuite.legal.matter.workstream-note-added",
	"matter.spend_linked":              "com.zoikosuite.legal.matter.spend-linked",
	"matter.spend_link_ended":          "com.zoikosuite.legal.matter.spend-link-ended",

	// Round 2 Q16 governed redrive of quarantined outbox events.
	"outbox.redrive_requested": "com.zoikosuite.legal.contract-outbox-redrive.requested",
	"outbox.redrive_executed":  "com.zoikosuite.legal.contract-outbox-redrive.executed",
	"outbox.redrive_rejected":  "com.zoikosuite.legal.contract-outbox-redrive.rejected",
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
	"contract":           {"contract_id"},
	"contract-deviation": {"payload.deviation_id"},
	"contract-variation": {"payload.variation_id"},
	"contract-execution-policy":   {"payload.policy_id"},
	"contract-execution-evidence": {"payload.submission_id"},
	"contract-signing-authority-profile": {"payload.profile_id"},
	"ip-review-policy":            {"payload.policy_id"},
	"ip-review-pack-constraint":   {"payload.constraint_id"},
	"contract-historical-evidence": {"payload.evidence_id"},
	"matter":             {"matter_id"},
	"ip-registration":    {"asset_id"},
	"contract-outbox-redrive": {"redrive_id"},
	"contract-tenant-containment": {"payload.tenant_switch_id"},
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
	case ContractEvent:
		facts = ev.legal
	case *ContractEvent:
		facts = ev.legal
	case IPEvent:
		facts = ev.legal
	case *IPEvent:
		facts = ev.legal
	case MatterEvent:
		facts = ev.legal
	case *MatterEvent:
		facts = ev.legal
	}

	classification := eventingenvelope.Confidential
	if aggregate == "matter" {
		// Legal matters carry privileged material.
		classification = eventingenvelope.Restricted
	}
	out, err := eventingenvelope.Beside(raw, eventingenvelope.Spec{
		Type:            canonical,
		Service:         "contract-lifecycle-svc",
		SchemaVersion:   SchemaVersion,
		ResidencyRegion: residencyRegion,
		Classification:  classification,
		AggregateType:   aggregate,
		AggregateID:     eventingenvelope.LookupString(raw, paths...),
		Legal:           legalContext(raw, facts),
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
