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
	"corporate_action.created":            "com.zoikosuite.legal.corporate-action.created",
	"corporate_action.updated":            "com.zoikosuite.legal.corporate-action.revised",
	"corporate_action.executed":           "com.zoikosuite.legal.corporate-action.executed",
	"share_class.created":                 "com.zoikosuite.legal.share-class.created",
	"share_transaction.proposed":          "com.zoikosuite.legal.share-transaction.proposed",
	"share_transaction.approved":          "com.zoikosuite.legal.share-transaction.approved",
	"share_transaction.registered":        "com.zoikosuite.legal.share-transaction.registered",
	"share_transaction.reversal_proposed": "com.zoikosuite.legal.share-transaction.reversal-proposed",
	"share_transaction.reversed":          "com.zoikosuite.legal.share-transaction.reversed",
	"shares.issued":                       "com.zoikosuite.legal.shares.issued",
	"shares.transferred":                  "com.zoikosuite.legal.shares.transferred",
	"shares.cancelled":                    "com.zoikosuite.legal.shares.cancelled",
	"ownership_snapshot.certified":        "com.zoikosuite.legal.ownership-snapshot.certified",
	"ownership_snapshot.invalidated":      "com.zoikosuite.legal.ownership-snapshot.invalidated",
	"beneficial_owner.declared":           "com.zoikosuite.legal.beneficial-owner.declared",
	"beneficial_owner.confirmed":          "com.zoikosuite.legal.beneficial-owner.confirmed",
	"beneficial_owner.ceased":             "com.zoikosuite.legal.beneficial-owner.ceased",
	"corporate_record.created":            "com.zoikosuite.legal.corporate-record.created",
	"corporate_record.approved":           "com.zoikosuite.legal.corporate-record.approved",
	"corporate_record.filing_submitted":   "com.zoikosuite.legal.corporate-record.filing-submitted",
	"corporate_record.filing_accepted":    "com.zoikosuite.legal.corporate-record.filing-accepted",
	"corporate_record.filing_rejected":    "com.zoikosuite.legal.corporate-record.filing-rejected",
	"corporate_record.effective":          "com.zoikosuite.legal.corporate-record.became-effective",
	"corporate_record.superseded":         "com.zoikosuite.legal.corporate-record.superseded",
	"corporate_record.withdrawn":          "com.zoikosuite.legal.corporate-record.withdrawn",
	"corporate_record.archived":           "com.zoikosuite.legal.corporate-record.archived",
	"office_appointment.proposed":         "com.zoikosuite.legal.office-appointment.proposed",
	"office_appointment.approved":         "com.zoikosuite.legal.office-appointment.approved",
	"office_appointment.recorded":         "com.zoikosuite.legal.office-appointment.recorded",
	"office_appointment.term_ending":      "com.zoikosuite.legal.office-appointment.term-ending",
	"office_appointment.term_expired":     "com.zoikosuite.legal.office-appointment.term-expired",
	"officer.resigned":                    "com.zoikosuite.legal.officer.resigned",
	"officer.removed":                     "com.zoikosuite.legal.officer.removed",
	"office_filing.recorded":              "com.zoikosuite.legal.office-filing.recorded",
	"register_evidence.attached":          "com.zoikosuite.legal.register-evidence.attached",
	"share_filing.submitted":              "com.zoikosuite.legal.share-filing.submitted",
	"share_filing.accepted":               "com.zoikosuite.legal.share-filing.accepted",
	"share_filing.rejected":               "com.zoikosuite.legal.share-filing.rejected",
	"share_filing.reviewed":               "com.zoikosuite.legal.share-filing.reviewed",
	"share_filing.resolved":               "com.zoikosuite.legal.share-filing.resolved",
	"share_filing.transport_received":     "com.zoikosuite.legal.share-filing.transport-received",
	"containment.switch.requested":        "com.zoikosuite.legal.share-filing-containment-switch.requested",
	"containment.switch.engaged":          "com.zoikosuite.legal.share-filing-containment-switch.engaged",
	"containment.switch.cancelled":        "com.zoikosuite.legal.share-filing-containment-switch.cancelled",
	"containment.switch.reviewed":         "com.zoikosuite.legal.share-filing-containment-switch.reviewed",
	"containment.switch.restored":         "com.zoikosuite.legal.share-filing-containment-switch.restored",
	"containment.switch.review_overdue":   "com.zoikosuite.legal.share-filing-containment-switch.review-overdue",
	"containment.switch.review_due_soon":  "com.zoikosuite.legal.share-filing-containment-switch.review-due-soon",
	// L21 tenant-wide emergency containment (separately governed from the per-entity switches above).
	"tenant_containment.requested":            "com.zoikosuite.legal.corporate-tenant-containment.requested",
	"tenant_containment.engaged":              "com.zoikosuite.legal.corporate-tenant-containment.engaged",
	"tenant_containment.cancelled":            "com.zoikosuite.legal.corporate-tenant-containment.cancelled",
	"tenant_containment.reviewed":             "com.zoikosuite.legal.corporate-tenant-containment.reviewed",
	"tenant_containment.restore_approved":     "com.zoikosuite.legal.corporate-tenant-containment.restore-approved",
	"tenant_containment.restored":             "com.zoikosuite.legal.corporate-tenant-containment.restored",
	"tenant_containment.review_overdue":       "com.zoikosuite.legal.corporate-tenant-containment.review-overdue",
	"tenant_containment.review_due_soon":      "com.zoikosuite.legal.corporate-tenant-containment.review-due-soon",
	"register_evidence.supersession_proposed": "com.zoikosuite.legal.register-evidence.supersession-proposed",
	"register_evidence.superseded":            "com.zoikosuite.legal.register-evidence.superseded",
	"register_evidence.restricted":            "com.zoikosuite.legal.register-evidence.restricted",
	// L20 cap-table certification.
	"cap_table_certification.submitted":            "com.zoikosuite.legal.cap-table-certification.submitted",
	"cap_table_certification.certified":            "com.zoikosuite.legal.cap-table-certification.certified",
	"cap_table_certification.rejected":             "com.zoikosuite.legal.cap-table-certification.rejected",
	"cap_table_certification.invalidated":          "com.zoikosuite.legal.cap-table-certification.invalidated",
	"cap_table_certification.revoked":              "com.zoikosuite.legal.cap-table-certification.revoked",
	"cap_table_certification.suspended":            "com.zoikosuite.legal.cap-table-certification.suspended",
	"cap_table_certification.revocation_requested": "com.zoikosuite.legal.cap-table-certification.revocation-requested",

	// Round 2 Q16 governed redrive of quarantined outbox events.
	"outbox.redrive_requested": "com.zoikosuite.legal.corporate-outbox-redrive.requested",
	"outbox.redrive_executed":  "com.zoikosuite.legal.corporate-outbox-redrive.executed",
	"outbox.redrive_rejected":  "com.zoikosuite.legal.corporate-outbox-redrive.rejected",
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
	"corporate-record":                {"payload.record_id", "action_id"},
	"share-filing-containment-switch": {"payload.switch_id"},
	"corporate-tenant-containment":    {"payload.tenant_switch_id"},
	"corporate-outbox-redrive":        {"redrive_id"},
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
	paths, ok := aggregateIDPaths[aggregate]
	if !ok {
		paths = []string{"action_id"}
	}

	var legal *eventingenvelope.LegalContext
	var facts *legalFacts
	switch ev := legacy.(type) {
	case Event:
		facts = ev.legal
	case *Event:
		facts = ev.legal
	}
	if facts != nil {
		legal = legalContext(raw, name, *facts)
	}

	out, err := eventingenvelope.Beside(raw, eventingenvelope.Spec{
		Type:            canonical,
		Service:         "corporate-actions-svc",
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
