package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/corporate-actions-svc/internal/outbox"
)

// Directive A10 (strict legal event payload). See c:\dev\LEGAL_A10_EVENT_PAYLOAD_DESIGN.md.
//
// The context is OPT-IN per event (PublishParams.LegalContext). An event that does not ask for it renders exactly the
// bytes it rendered before. Tenant-wide events (L21) and the redrive audit events do not ask: a tenant-wide switch has
// no legal entity and none is invented for it.

// legalFacts are the values a call site could source for the A10 attributes. Anything nil/empty is not known.
type legalFacts struct {
	rowVersion *int64
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// certifying are the event types whose effective time may not be UNKNOWN. The legal owners have not said which
// corporate-actions events certify a legal fact, and this service has no effective-date source on its aggregates, so
// none is treated as certifying: every event states effectiveatstate=UNKNOWN. Needs decision.
var certifying = map[string]bool{}

// IsCertifying reports whether the legacy event type certifies a legal fact.
func IsCertifying(legacyType string) bool { return certifying[legacyType] }

// evidencePaths are the payload members that already hold an evidence reference for some event.
var evidencePaths = []string{
	"payload.evidence_ref", "payload.end_evidence_ref", "payload.suspend_evidence_ref",
}

// legalContext builds the A10 attributes for one event. It states a value only where the service has it and says so
// explicitly where it does not: no jurisdiction or profile is configured on this service's records, effective time is
// UNKNOWN, and an event whose payload carries no evidence reference is NOT_CHECKED.
func legalContext(raw []byte, name string, f legalFacts) *eventingenvelope.LegalContext {
	c := &eventingenvelope.LegalContext{
		AggregateRowVersion: f.rowVersion,
		JurisdictionState:   eventingenvelope.StateNotConfigured,
		ProfileState:        eventingenvelope.StateNotConfigured,
	}
	if !IsCertifying(name) {
		c.EffectiveAtState = eventingenvelope.StateUnknown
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

// checkPublication validates a row about to be delivered. A row that carries none of the A10 attributes (written before
// A10, or an event that does not take part: tenant-wide, redrive audit) is delivered as it always was. In enforce mode
// a malformed row is returned as a permanent error: the relay quarantines it with reason MALFORMED_EVENT, keeps it in
// outbox_events, and the governed redrive replays it.
func checkPublication(log *zap.Logger, outboxEventID string, payload []byte) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(payload, &m) != nil || m["specversion"] == nil {
		return nil
	}
	if m["effectiveatstate"] == nil && m["evidencestate"] == nil && m["jurisdictionstate"] == nil {
		return nil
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

// NewSystemRunID returns a fresh correlation id for ONE run of a system sweep (no human command, no inbound request). Every
// event the run emits carries it as correlation and causation id; a new run gets a new one. The id names the run only: it is
// never an actor identity, and the sweep's own "system:..." actor id remains the marker that the event is system-originated.
func NewSystemRunID() string { return uuid.NewString() }
