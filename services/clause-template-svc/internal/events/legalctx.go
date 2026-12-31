package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/clause-template-svc/internal/outbox"
)

// Directive A10 (strict legal event payload), rolled out from the board-resolutions-svc pilot. See
// c:\dev\LEGAL_A10_EVENT_PAYLOAD_DESIGN.md.

// legalFacts are the values a call site could source for the A10 attributes. Anything nil/empty is not known.
type legalFacts struct {
	// aggregateID is the id the row version belongs to. The version is stated only when it is the id the envelope's
	// subject names.
	aggregateID string
	rowVersion  *int64
	effectiveAt *time.Time
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// certifying are the legacy event types that certify a legal fact: their effective time may not be UNKNOWN. The legal
// owners have not said which clause-library events certify, so none is treated as certifying and no effective time is
// stated (clauses, templates and deviation rules do carry an effective_from; wire it to the events the owners name, with
// the type added here, never before). An effective time is never invented.
var certifying = map[string]bool{}

// IsCertifying reports whether the legacy event type certifies a legal fact.
func IsCertifying(legacyType string) bool { return certifying[legacyType] }

// evidencePaths are the payload members that already hold an evidence reference. No clause-library payload carries one
// today, so every event is NOT_CHECKED until the owners define the evidence source or the non-evidentiary reasons.
var evidencePaths = []string{"payload.evidence_ref"}

// legalContext builds the A10 attributes for one event. It states a value only where the service has it, and says so
// explicitly (UNKNOWN / NOT_CONFIGURED / NOT_CHECKED) where it does not. Jurisdiction is KNOWN where the entity has
// one and NOT_CONFIGURED where it does not; this service resolves no jurisdiction profile or rule pack version, so the
// profile is NOT_CONFIGURED on every event; it has not decided which events are
// non-evidentiary, so an event whose payload carries no evidence reference is NOT_CHECKED.
func legalContext(raw []byte, name, subjectID string, f legalFacts) (*eventingenvelope.LegalContext, *time.Time) {
	c := &eventingenvelope.LegalContext{ProfileState: eventingenvelope.StateNotConfigured}
	// The jurisdiction is the one the legacy envelope already carries (the clause's, template's or rule's own jurisdiction_id).
	if strings.TrimSpace(eventingenvelope.LookupString(raw, "jurisdiction")) != "" {
		c.JurisdictionState = eventingenvelope.StateKnown
	} else {
		c.JurisdictionState = eventingenvelope.StateNotConfigured
	}
	if f.rowVersion != nil && f.aggregateID != "" && f.aggregateID == subjectID {
		c.AggregateRowVersion = f.rowVersion
	}
	var eff *time.Time
	switch {
	case f.effectiveAt != nil:
		eff = f.effectiveAt
		c.EffectiveAtState = eventingenvelope.StateKnown
	case !IsCertifying(name):
		c.EffectiveAtState = eventingenvelope.StateUnknown
	}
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
// none of them and is delivered as it always was. In enforce mode a malformed row is returned as a permanent error:
// the relay's existing mechanism quarantines it, keeps it in outbox_events, and the governed redrive replays it.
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
