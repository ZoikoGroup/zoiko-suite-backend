package envelope

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

// Beside renders the ZS-EVENT-001 envelope beside a producer's own pre-standard
// envelope (expand / contract). It is New with legacy fields on, for a producer
// whose legacy envelope has members New does not know about (occurred_at,
// event_version, contract_id and the like): every member of legacy stays on the
// wire with exactly the value it has today, and the canonical attributes are
// added under the names the legacy envelope does not use.
//
// LegacyType, TenantID, LegalEntityID, ActorID, CorrelationID, CausationID,
// Jurisdiction, OccurredAt and Data are read from legacy (event_type, tenant_id,
// ..., occurred_at or emitted_at, payload), so s carries only what the legacy
// envelope cannot say: Type, Service, SchemaVersion, ResidencyRegion,
// Classification and the aggregate. The canonical id is the legacy event_id, so
// a consumer de-duplicating on either name sees one event.
//
// The wire carries no aggregateid: these producers have no per-aggregate version
// sequence, and ZoikoSuite's inbox refuses an aggregate id without one. The
// aggregate is still named by subject.
func Beside(legacy []byte, s Spec) ([]byte, error) {
	var old map[string]json.RawMessage
	if err := json.Unmarshal(legacy, &old); err != nil {
		return nil, invalid("legacy envelope is not a JSON object: %v", err)
	}
	str := func(k string) string {
		var v string
		_ = json.Unmarshal(old[k], &v)
		return v
	}
	s.LegacyType = str("event_type")
	s.TenantID = str("tenant_id")
	s.LegalEntityID = str("legal_entity_id")
	s.ActorID = str("actor_id")
	s.CorrelationID = str("correlation_id")
	s.CausationID = str("causation_id")
	s.Jurisdiction = str("jurisdiction")
	s.OmitLegacyFields = false
	for _, k := range []string{"occurred_at", "emitted_at"} {
		if t, err := time.Parse(time.RFC3339Nano, str(k)); err == nil {
			s.OccurredAt = t
			break
		}
	}
	// data must be a JSON object; a payload that is not one is wrapped, and the
	// legacy payload member keeps the original value either way.
	payload := bytes.TrimSpace(old["payload"])
	switch {
	case len(payload) == 0 || string(payload) == "null":
		s.Data = json.RawMessage(`{}`)
	case payload[0] != '{':
		s.Data = map[string]json.RawMessage{"value": payload}
	default:
		s.Data = json.RawMessage(payload)
	}
	if s.AggregateID == "" {
		s.AggregateType = ""
	}

	env, err := New(s)
	if err != nil {
		return nil, err
	}
	if id := str("event_id"); id != "" {
		env.ID = id
	}
	rendered, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{}
	if err := json.Unmarshal(rendered, &out); err != nil {
		return nil, err
	}
	delete(out, "aggregateid")
	for k, v := range old {
		out[k] = v
	}
	return json.Marshal(out)
}

// Reseal recomputes payloadhash over the data member as it is about to be
// delivered. An outbox that stores the envelope as JSONB re-orders keys, which
// would otherwise leave the hash describing bytes no consumer ever receives.
// Anything that is not a canonical envelope (an older outbox row) is returned
// untouched.
func Reseal(rendered []byte) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rendered, &m); err != nil || m["specversion"] == nil || m["data"] == nil {
		return rendered
	}
	var data bytes.Buffer
	if err := json.Compact(&data, m["data"]); err != nil {
		return rendered
	}
	hash, err := json.Marshal(PayloadHash(data.Bytes()))
	if err != nil {
		return rendered
	}
	m["payloadhash"] = hash
	out, err := json.Marshal(m)
	if err != nil {
		return rendered
	}
	return out
}

// LookupString returns the first non-empty string found at one of the dotted
// paths of a JSON object, for example "payload.deviation_id".
func LookupString(raw []byte, paths ...string) string {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return ""
	}
	for _, p := range paths {
		var v any = root
		for _, key := range strings.Split(p, ".") {
			m, ok := v.(map[string]any)
			if !ok {
				v = nil
				break
			}
			v = m[key]
		}
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}
