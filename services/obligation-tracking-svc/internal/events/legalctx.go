package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/obligation-tracking-svc/internal/outbox"
)

// Directive A10 (strict legal event payload). See c:\dev\LEGAL_A10_EVENT_PAYLOAD_DESIGN.md; same shape as the
// board-resolutions-svc pilot.

// legalFacts are the values a call site could source for the A10 attributes. Anything nil/empty is not known.
type legalFacts struct {
	rowVersion  *int64
	effectiveAt *time.Time
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// certifying are the event types that certify a legal fact: their effective time may not be UNKNOWN. The legal owners
// have not said which of this service's events certify, and none has an effective-date source here, so none is treated
// as certifying (their effective time is stated UNKNOWN).
var certifying = map[string]bool{}

// IsCertifying reports whether the legacy event type certifies a legal fact.
func IsCertifying(legacyType string) bool { return certifying[legacyType] }

// IsTenantWide reports whether the legacy event type belongs to a tenant-wide switch (L21). Such an event has no legal
// entity and never will: there is no tenant-level entity to put there, so none is invented.
func IsTenantWide(legacyType string) bool { return strings.HasPrefix(legacyType, "tenant_containment.") }

// evidencePaths are the payload members that already hold a single evidence reference for some event.
var evidencePaths = []string{
	"payload.evidence_ref", "payload.remedy_fulfilment_record.evidence_ref",
}

// legalContext builds the A10 attributes for one event. It states a value only where the service has it, and says so
// explicitly (UNKNOWN / NOT_CONFIGURED / NOT_CHECKED) where it does not. This service has no jurisdiction on an
// obligation or dispute and resolves no jurisdiction profile or rule pack for them, so those are NOT_CONFIGURED on every
// event; an event whose payload carries no single evidence reference is NOT_CHECKED.
func legalContext(raw []byte, name string, f legalFacts) (*eventingenvelope.LegalContext, *time.Time) {
	c := &eventingenvelope.LegalContext{
		AggregateRowVersion: f.rowVersion,
		JurisdictionState:   eventingenvelope.StateNotConfigured,
		ProfileState:        eventingenvelope.StateNotConfigured,
	}
	var eff *time.Time
	switch {
	case f.effectiveAt != nil:
		eff = f.effectiveAt
		c.EffectiveAtState = eventingenvelope.StateKnown
	case !IsCertifying(name):
		c.EffectiveAtState = eventingenvelope.StateUnknown
	}
	paths := evidencePaths
	if name == "obligation.evidence_recorded" {
		paths = append(append([]string{}, paths...), "payload.reference")
	}
	if ref := eventingenvelope.LookupString(raw, paths...); ref != "" {
		c.EvidenceRef, c.EvidenceState = ref, eventingenvelope.EvidenceReferenced
	} else {
		c.EvidenceState = eventingenvelope.EvidenceNotChecked
	}
	return c, eff
}

// Publication-time validation (A10): report (default) or enforce.
const (
	StrictReport  = 1
	StrictEnforce = 2
)

var strictMode atomic.Int32

func init() { strictMode.Store(StrictReport) }

// SetStrictPayload sets the flag EVENT_STRICT_PAYLOAD: false (default) reports malformed events in the log and still
// delivers them; true refuses to deliver them and quarantines the outbox row.
func SetStrictPayload(enforce bool) {
	if enforce {
		strictMode.Store(StrictEnforce)
		return
	}
	strictMode.Store(StrictReport)
}

// QuarantineMalformedEvent is the quarantine_reason given to an outbox row that failed A10 validation.
const QuarantineMalformedEvent = "MALFORMED_EVENT"

// checkPublication validates a row about to be delivered. A row written before the A10 attributes existed carries
// none of them and is delivered as it always was (it cannot be repaired, and quarantining the existing backlog would
// stall every aggregate). In enforce mode a malformed row is returned as a permanent error: the relay's existing
// mechanism quarantines it, keeps it in outbox_events, and the governed redrive replays it.
//
// A tenant-wide event has no legalentityid by design; that one member is not counted as missing for it (it is logged as
// a gap), every other rule applies.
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
	if IsTenantWide(name) {
		kept := v.Missing[:0:0]
		for _, k := range v.Missing {
			if k == "legalentityid" {
				v.Gaps = append(v.Gaps, "legalentityid (tenant-wide event)")
				continue
			}
			kept = append(kept, k)
		}
		v.Missing = kept
	}
	if v.OK() {
		return nil
	}
	fields := []zap.Field{zap.String("outbox_event_id", outboxEventID), zap.String("event_type", name), zap.Strings("missing", v.Missing)}
	if strictMode.Load() == StrictEnforce {
		if log != nil {
			log.Error("event refused: malformed legal event payload (A10); the row is quarantined", fields...)
		}
		return outbox.PermanentWithReason(fmt.Errorf("malformed legal event, missing: %s", strings.Join(v.Missing, ", ")), QuarantineMalformedEvent)
	}
	if log != nil {
		log.Warn("malformed legal event payload (A10, report only; EVENT_STRICT_PAYLOAD is off)", fields...)
	}
	return nil
}
