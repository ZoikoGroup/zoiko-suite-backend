package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/filing-tracker-svc/internal/outbox"
)

// Directive A10 (strict legal event payload). See c:\dev\LEGAL_A10_EVENT_PAYLOAD_DESIGN.md; same shape as the
// board-resolutions pilot.
//
// An event carries the A10 context only when its call site supplied LegalFacts (WithLegal). Tenant-wide containment events
// are never given any: they have no legal entity, and none is invented, so they render exactly as before and the
// publication check treats them as events that pre-date A10.

// LegalFacts are the values a call site could source for the A10 attributes. Anything nil/empty is not known.
type LegalFacts struct {
	// RowVersion is the row_version of the aggregate the event describes, after the write; nil when unknown.
	RowVersion *int64
	// EvidenceRef is a reference the event's own payload already carries ("" when it carries none).
	EvidenceRef string
	set         bool
}

// NewLegalFacts marks facts as supplied.
func NewLegalFacts(rowVersion *int64, evidenceRef string) LegalFacts {
	if rowVersion != nil && *rowVersion < 1 {
		rowVersion = nil
	}
	return LegalFacts{RowVersion: rowVersion, EvidenceRef: evidenceRef, set: true}
}

// legalContext builds the A10 attributes for one event. It states a value only where the service has it and says so
// explicitly (UNKNOWN / NOT_CONFIGURED / NOT_CHECKED) where it does not. No event of this service is treated as
// certifying yet (the legal owners have not said which are), so effective time is UNKNOWN on every event.
func legalContext(jurisdiction string, f LegalFacts) *eventingenvelope.LegalContext {
	c := &eventingenvelope.LegalContext{
		AggregateRowVersion: f.RowVersion,
		EffectiveAtState:    eventingenvelope.StateUnknown,
		ProfileState:        eventingenvelope.StateNotConfigured,
	}
	if strings.TrimSpace(jurisdiction) != "" {
		c.JurisdictionState = eventingenvelope.StateKnown
	} else {
		c.JurisdictionState = eventingenvelope.StateNotConfigured
	}
	if f.EvidenceRef != "" {
		c.EvidenceRef, c.EvidenceState = f.EvidenceRef, eventingenvelope.EvidenceReferenced
	} else {
		c.EvidenceState = eventingenvelope.EvidenceNotChecked
	}
	return c
}

// IsCertifying reports whether the legacy event type certifies a legal fact. None does until the legal owners decide.
func IsCertifying(string) bool { return false }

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

// checkPublication validates a row about to be delivered. A row that carries none of the A10 attributes (written
// before A10, or a tenant-wide event) is delivered as it always was. In enforce mode a malformed row is returned as a
// permanent error: the relay quarantines it, keeps it in outbox_events, and the governed redrive replays it.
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
