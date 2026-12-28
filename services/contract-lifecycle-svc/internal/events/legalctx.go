package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/contract-lifecycle-svc/internal/outbox"
)

// Directive A10 (strict legal event payload). Same shape as the board-resolutions pilot; see
// c:\dev\LEGAL_A10_EVENT_PAYLOAD_DESIGN.md.

// legalFacts are the values a call site could source for the A10 attributes. Anything nil is not known.
type legalFacts struct {
	rowVersion *int64
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// certifying are the event types that certify a legal fact: their effective time may not be UNKNOWN. The legal owners
// have not named which contract-lifecycle events certify, so none is treated as certifying and every event states
// effectiveatstate=UNKNOWN. Add a legacy event type here only on their decision (and then also supply its effective date).
var certifying = map[string]bool{}

// IsCertifying reports whether the legacy event type certifies a legal fact.
func IsCertifying(legacyType string) bool { return certifying[legacyType] }

// evidencePaths are the payload members that already hold an evidence reference for some event.
var evidencePaths = []string{
	"payload.evidence_ref", "payload.approval_evidence_ref", "payload.authority_evidence_ref",
	"payload.verification_evidence_ref", "payload.instrument_evidence_ref",
}

// legalContext builds the A10 attributes for one event. It states a value only where the service has it and says so
// explicitly (UNKNOWN / NOT_CONFIGURED / NOT_CHECKED) where it does not. Jurisdiction is KNOWN only when the legacy
// envelope carries one (none of this service's event builders sets it today); this service resolves no jurisdiction
// profile or rule pack version into events, so profilestate is NOT_CONFIGURED.
func legalContext(raw []byte, f legalFacts) *eventingenvelope.LegalContext {
	c := &eventingenvelope.LegalContext{
		AggregateRowVersion: f.rowVersion,
		EffectiveAtState:    eventingenvelope.StateUnknown,
		ProfileState:        eventingenvelope.StateNotConfigured,
	}
	if eventingenvelope.LookupString(raw, "jurisdiction") != "" {
		c.JurisdictionState = eventingenvelope.StateKnown
	} else {
		c.JurisdictionState = eventingenvelope.StateNotConfigured
	}
	if ref := eventingenvelope.LookupString(raw, evidencePaths...); ref != "" {
		c.EvidenceRef, c.EvidenceState = ref, eventingenvelope.EvidenceReferenced
	} else {
		c.EvidenceState = eventingenvelope.EvidenceNotChecked
	}
	return c
}

// Publication-time validation (A10): report (default) or enforce.
const (
	StrictReport  = 1
	StrictEnforce = 2
)

var strictMode atomic.Int32

func init() { strictMode.Store(StrictReport) }

// SetStrictPayload sets EVENT_STRICT_PAYLOAD: false (default) reports malformed events in the log and still delivers
// them; true refuses to deliver them and quarantines the outbox row.
func SetStrictPayload(enforce bool) {
	if enforce {
		strictMode.Store(StrictEnforce)
		return
	}
	strictMode.Store(StrictReport)
}

// QuarantineMalformedEvent is the quarantine_reason given to an outbox row that failed A10 validation.
const QuarantineMalformedEvent = "MALFORMED_EVENT"

// tenantLevelAggregates are canonical aggregates that belong to a tenant, not to one legal entity: their events carry
// no legalentityid, and none is invented for them. A missing legalentityid on these is by design, not malformed.
var tenantLevelAggregates = map[string]bool{
	"contract-tenant-containment":        true,
	"contract-execution-policy":          true,
	"contract-signing-authority-profile": true,
	"ip-review-pack-constraint":          true,
	"contract-outbox-redrive":            true,
}

// missingAfterExemptions removes the legalentityid finding for tenant-level aggregates.
func missingAfterExemptions(missing []string, canonicalType string) []string {
	parts := strings.Split(canonicalType, ".")
	if len(parts) < 4 || !tenantLevelAggregates[parts[3]] {
		return missing
	}
	out := make([]string, 0, len(missing))
	for _, m := range missing {
		if m != "legalentityid" {
			out = append(out, m)
		}
	}
	return out
}

// checkPublication validates a row about to be delivered. A row written before the A10 attributes existed carries
// none of them and is delivered as it always was. In enforce mode a malformed row is returned as a permanent error:
// the relay quarantines it (MALFORMED_EVENT), keeps it in outbox_events, and the governed redrive replays it.
func checkPublication(log *zap.Logger, outboxEventID string, payload []byte) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(payload, &m) != nil || m["specversion"] == nil {
		return nil
	}
	if m["effectiveatstate"] == nil && m["evidencestate"] == nil && m["jurisdictionstate"] == nil {
		return nil // written before A10
	}
	name := eventingenvelope.LookupString(payload, "event_type")
	v := eventingenvelope.ValidateLegal(payload, eventingenvelope.LegalOptions{Certifying: IsCertifying(name)})
	missing := missingAfterExemptions(v.Missing, eventingenvelope.LookupString(payload, "type"))
	if len(missing) == 0 {
		return nil
	}
	fields := []zap.Field{zap.String("outbox_event_id", outboxEventID), zap.String("event_type", name), zap.Strings("missing", missing)}
	if strictMode.Load() == StrictEnforce {
		if log != nil {
			log.Error("event refused: malformed legal event payload (A10); the row is quarantined", fields...)
		}
		return outbox.PermanentWithReason(fmt.Errorf("malformed legal event, missing: %s", strings.Join(missing, ", ")), QuarantineMalformedEvent)
	}
	if log != nil {
		log.Warn("malformed legal event payload (A10, report only; EVENT_STRICT_PAYLOAD is off)", fields...)
	}
	return nil
}
