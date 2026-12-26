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
	"meeting.created":                          "com.zoikosuite.legal.meeting.created",
	"meeting.started":                          "com.zoikosuite.legal.meeting.started",
	"meeting.adjourned":                        "com.zoikosuite.legal.meeting.adjourned",
	"meeting.resumed":                          "com.zoikosuite.legal.meeting.resumed",
	"meeting.cancelled":                        "com.zoikosuite.legal.meeting.cancelled",
	"meeting.completed":                        "com.zoikosuite.legal.meeting.completed",
	"resolution.created":                       "com.zoikosuite.legal.corporate-resolution.created",
	"resolution.proposed":                      "com.zoikosuite.legal.corporate-resolution.proposed",
	"resolution.voting_opened":                 "com.zoikosuite.legal.corporate-resolution.voting-opened",
	"resolution.vote_cast":                     "com.zoikosuite.legal.corporate-resolution.vote-cast",
	"resolution.consent_recorded":              "com.zoikosuite.legal.corporate-resolution.consent-recorded",
	"resolution.roster_synced":                 "com.zoikosuite.legal.corporate-resolution.roster-synced",
	"resolution.quorum_satisfied":              "com.zoikosuite.legal.corporate-resolution.quorum-satisfied",
	"resolution.passed":                        "com.zoikosuite.legal.corporate-resolution.adopted",
	"resolution.failed":                        "com.zoikosuite.legal.corporate-resolution.failed",
	"resolution.superseded":                    "com.zoikosuite.legal.corporate-resolution.superseded",
	"resolution.text_amended":                  "com.zoikosuite.legal.corporate-resolution.text-amended",
	"resolution.conflict_declared":             "com.zoikosuite.legal.corporate-resolution.conflict-declared",
	"resolution.minutes_approved":              "com.zoikosuite.legal.corporate-resolution.minutes-approved",
	"resolution.archived":                      "com.zoikosuite.legal.corporate-resolution.archived",
	"resolution.executed":                      "com.zoikosuite.legal.corporate-resolution.executed",
	"resolution.entitlement_snapshot_created":  "com.zoikosuite.legal.corporate-resolution.entitlement-snapshot-created",
	"resolution.proxy_recorded":                "com.zoikosuite.legal.corporate-resolution.proxy-recorded",
	"resolution.proxy_verified":                "com.zoikosuite.legal.corporate-resolution.proxy-verified",
	"resolution.proxy_revoked":                 "com.zoikosuite.legal.corporate-resolution.proxy-revoked",
	"resolution.entitlement_conflict_declared": "com.zoikosuite.legal.corporate-resolution.entitlement-conflict-declared",
	"resolution.ballot_cast":                   "com.zoikosuite.legal.corporate-resolution.ballot-recorded",
	"resolution.certified":                     "com.zoikosuite.legal.corporate-resolution.certified",
	"resolution.voting_restarted":              "com.zoikosuite.legal.corporate-resolution.voting-restarted",
	"resolution.external_adoption_recorded":    "com.zoikosuite.legal.corporate-resolution.external-adoption-recorded",
	"resolution.external_adoption_verified":    "com.zoikosuite.legal.corporate-resolution.external-adoption-verified",
	"voting_policy.created":                    "com.zoikosuite.legal.voting-policy.created",
	"voting_policy.approved":                   "com.zoikosuite.legal.voting-policy.approved",
	"voting_policy.retired":                    "com.zoikosuite.legal.voting-policy.retired",
	"identity_binding.recorded":                "com.zoikosuite.legal.identity-binding.recorded",
	"identity_binding.verified":                "com.zoikosuite.legal.identity-binding.verified",
	"identity_binding.revoked":                 "com.zoikosuite.legal.identity-binding.revoked",
	"containment.switch.requested":             "com.zoikosuite.legal.resolution-containment-switch.requested",
	"containment.switch.engaged":               "com.zoikosuite.legal.resolution-containment-switch.engaged",
	"containment.switch.cancelled":             "com.zoikosuite.legal.resolution-containment-switch.cancelled",
	"containment.switch.reviewed":              "com.zoikosuite.legal.resolution-containment-switch.reviewed",
	"containment.switch.restored":              "com.zoikosuite.legal.resolution-containment-switch.restored",
	"containment.switch.review_overdue":        "com.zoikosuite.legal.resolution-containment-switch.review-overdue",

	// L21 tenant-wide emergency containment (separately governed from the per-entity switches above).
	"tenant_containment.requested":        "com.zoikosuite.legal.resolution-tenant-containment.requested",
	"tenant_containment.engaged":          "com.zoikosuite.legal.resolution-tenant-containment.engaged",
	"tenant_containment.cancelled":        "com.zoikosuite.legal.resolution-tenant-containment.cancelled",
	"tenant_containment.reviewed":         "com.zoikosuite.legal.resolution-tenant-containment.reviewed",
	"tenant_containment.restore_approved": "com.zoikosuite.legal.resolution-tenant-containment.restore-approved",
	"tenant_containment.restored":         "com.zoikosuite.legal.resolution-tenant-containment.restored",
	"tenant_containment.review_overdue":   "com.zoikosuite.legal.resolution-tenant-containment.review-overdue",

	// Round 2 S7 governed redrive of quarantined outbox events.
	"outbox.redrive_requested": "com.zoikosuite.legal.board-outbox-redrive.requested",
	"outbox.redrive_executed":  "com.zoikosuite.legal.board-outbox-redrive.executed",
	"outbox.redrive_rejected":  "com.zoikosuite.legal.board-outbox-redrive.rejected",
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
	legal, effectiveAt := legalContext(raw, name, facts)

	out, err := eventingenvelope.Beside(raw, eventingenvelope.Spec{
		Type:            canonical,
		Service:         "board-resolutions-svc",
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
