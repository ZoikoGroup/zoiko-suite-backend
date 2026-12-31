package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/board-resolutions-svc/internal/outbox"
)

// Directive A10 (strict legal event payload), pilot. See c:\dev\LEGAL_A10_EVENT_PAYLOAD_DESIGN.md.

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

// certifying are the event types that certify a legal fact about a resolution: their effective time may not be
// UNKNOWN. Which other events certify (minutes approval, external adoption verification, voting policy approval) is
// a decision for the legal owners; until then they are treated as non-certifying.
var certifying = map[string]bool{
	"resolution.passed":    true,
	"resolution.certified": true,
	"resolution.executed":  true,
}

// IsCertifying reports whether the legacy event type certifies a legal fact.
func IsCertifying(legacyType string) bool { return certifying[legacyType] }

// evidencePaths are the payload members that already hold an evidence reference for some event.
var evidencePaths = []string{
	"payload.evidence_ref", "payload.approval_evidence_ref", "payload.authority_evidence_ref",
	"payload.verification_evidence_ref", "payload.instrument_evidence_ref",
}

// legalContext builds the A10 attributes for one event. It states a value only where the service has it, and says
// so explicitly (UNKNOWN / NOT_CONFIGURED / NOT_CHECKED) where it does not. This service has no jurisdiction and no
// jurisdiction profile or rule pack, so those are NOT_CONFIGURED on every event; it has not decided which events are
// non-evidentiary, so an event whose payload carries no evidence reference is NOT_CHECKED.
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
	// A certifying event with no source for its effective time states nothing: ValidateLegal reports it missing.
	if ref := eventingenvelope.LookupString(raw, evidencePaths...); ref != "" {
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
// mechanism quarantines it, keeps it in outbox_events, and the governed redrive (S7) replays it.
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
