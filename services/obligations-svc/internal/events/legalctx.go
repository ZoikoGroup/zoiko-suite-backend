package events

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	eventingenvelope "zoiko.io/eventing/envelope"

	"zoiko.io/obligations-svc/internal/domain"
)

// Directive A10 (strict legal event payload), rolled out from the board-resolutions-svc pilot. See
// c:\dev\LEGAL_A10_EVENT_PAYLOAD_DESIGN.md.

// LegalFacts are the values a call site could source for the A10 attributes. Anything nil/empty is not known.
type LegalFacts struct {
	// AggregateID is the id the RowVersion belongs to. The version is stated only when it is the id the envelope's
	// subject names.
	AggregateID string
	// RowVersion is the aggregate's row_version read after the write.
	RowVersion *int64
}

// legalLegacy carries a legacy envelope together with the A10 facts the call site has. It marshals as the legacy
// envelope alone, so nothing is added to the legacy wire shape.
type legalLegacy struct {
	legacy any
	facts  LegalFacts
}

func (l legalLegacy) MarshalJSON() ([]byte, error) { return json.Marshal(l.legacy) }

// WithLegal attaches facts to a legacy envelope for Canonical / BuildEnvelope.
func WithLegal(legacy any, f LegalFacts) any { return legalLegacy{legacy: legacy, facts: f} }

// certifying are the legacy event types that certify a legal fact: their effective time may not be UNKNOWN. The legal
// owners have not said which obligation events certify, so none is treated as certifying and no effective time is
// stated (clock state events do carry a payload effective_at; wire it to the events the owners name, with the type
// added here, never before). An effective time is never invented.
var certifying = map[string]bool{}

// IsCertifying reports whether the legacy event type certifies a legal fact.
func IsCertifying(legacyType string) bool { return certifying[legacyType] }

// legalContext builds the A10 attributes for one event. It states a value only where the service has it, and says so
// explicitly (UNKNOWN / NOT_CONFIGURED / NOT_CHECKED) where it does not:
//   - jurisdiction: KNOWN where the legacy envelope names one, else NOT_CONFIGURED;
//   - pack: the pack version id of the event's own rule_refs where it has one, else NOT_CONFIGURED (no jurisdiction
//     profile version exists in this service);
//   - evidence: NOT_CHECKED (an event may carry several evidence references, the envelope holds one, and the owners have
//     not defined which events are non-evidentiary).
func legalContext(raw []byte, name, subjectID string, f LegalFacts) (*eventingenvelope.LegalContext, *time.Time) {
	c := &eventingenvelope.LegalContext{EvidenceState: eventingenvelope.EvidenceNotChecked}
	if strings.TrimSpace(eventingenvelope.LookupString(raw, "jurisdiction")) != "" {
		c.JurisdictionState = eventingenvelope.StateKnown
	} else {
		c.JurisdictionState = eventingenvelope.StateNotConfigured
	}
	if pack := eventingenvelope.LookupString(raw, "rule_refs.pack_version_id"); pack != "" {
		c.PackVersion, c.ProfileState = pack, eventingenvelope.StateKnown
	} else {
		c.ProfileState = eventingenvelope.StateNotConfigured
	}
	if f.RowVersion != nil && f.AggregateID != "" && f.AggregateID == subjectID {
		c.AggregateRowVersion = f.RowVersion
	}
	if !IsCertifying(name) {
		c.EffectiveAtState = eventingenvelope.StateUnknown
	}
	// A certifying event with no source for its effective time states nothing: ValidateLegal reports it missing.
	return c, nil
}

// withCausation returns raw with causation_id set to the correlation id when the legacy envelope names no cause: the
// command that triggered the event is its cause. A cause the producer already names is kept as it is.
func withCausation(raw []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	var cause, corr string
	_ = json.Unmarshal(m["causation_id"], &cause)
	_ = json.Unmarshal(m["correlation_id"], &corr)
	if cause != "" || corr == "" {
		return raw
	}
	m["causation_id"], _ = json.Marshal(corr)
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// Publication-time validation (A10): report (default) or enforce.
const (
	StrictReport  = 1
	StrictEnforce = 2
)

var strictMode atomic.Int32

func init() { strictMode.Store(StrictReport) }

// SetStrictPayload sets the flag EVENT_STRICT_PAYLOAD: false (default) reports malformed events in the log and still
// delivers them; true refuses to deliver them and parks the outbox row.
func SetStrictPayload(enforce bool) {
	if enforce {
		strictMode.Store(StrictEnforce)
		return
	}
	strictMode.Store(StrictReport)
}

// QuarantineMalformedEvent is the reason given to an outbox row that failed A10 validation. It is the prefix of the
// parked row's last_error (the outbox has no reason column and none is added).
const QuarantineMalformedEvent = "MALFORMED_EVENT"

// checkPublication validates a row about to be delivered. A row written before the A10 attributes existed carries
// none of them and is delivered as it always was. In enforce mode a malformed row is returned as a permanent error:
// the relay parks it at once (status FAILED), keeps it in event_outbox, and the governed redrive replays it.
func checkPublication(log *zap.Logger, key string, payload []byte) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(payload, &m) != nil || m["specversion"] == nil {
		return nil
	}
	if m["effectiveatstate"] == nil && m["evidencestate"] == nil && m["jurisdictionstate"] == nil {
		return nil // written before A10
	}
	name := eventingenvelope.LookupString(payload, "event_type")
	v := eventingenvelope.ValidateLegal(payload, eventingenvelope.LegalOptions{Certifying: IsCertifying(name)})
	v.Missing = withoutObjectSubject(payload, v.Missing)
	if v.OK() {
		return nil
	}
	fields := []zap.Field{zap.String("key", key), zap.String("event_type", name), zap.Strings("missing", v.Missing)}
	if strictMode.Load() == StrictEnforce {
		if log != nil {
			log.Error("event refused: malformed legal event payload (A10); the row is parked", fields...)
		}
		return &domain.PermanentPublishError{Reason: QuarantineMalformedEvent, Err: fmt.Errorf("missing: %s", strings.Join(v.Missing, ", "))}
	}
	if log != nil {
		log.Warn("malformed legal event payload (A10, report only; EVENT_STRICT_PAYLOAD is off)", fields...)
	}
	return nil
}

// withoutObjectSubject drops "subject" from missing when the event's own legacy subject member is an object naming a
// type and an id. Clock, licence and deadline events carry such a member ({"type","id"[,"version"]}), and Beside keeps
// every legacy member as it is, so it replaces the canonical subject URN on the wire (a pre-existing collision; the legacy
// member cannot change without a contract change). That object does name the aggregate type and id, so it is not "missing".
func withoutObjectSubject(payload []byte, missing []string) []string {
	var m struct {
		Subject json.RawMessage `json:"subject"`
	}
	var s struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if json.Unmarshal(payload, &m) != nil || json.Unmarshal(m.Subject, &s) != nil || s.Type == "" || s.ID == "" {
		return missing
	}
	out := missing[:0:0]
	for _, k := range missing {
		if k != "subject" {
			out = append(out, k)
		}
	}
	return out
}
