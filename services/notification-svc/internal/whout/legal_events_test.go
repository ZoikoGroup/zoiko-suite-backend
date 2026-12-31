package whout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"zoiko.io/eventing/inbox"
)

// testdata/legal_events holds exact envelopes as the eight legal services emit them: the legacy members with the
// ZS-EVENT-001 attributes beside them and no aggregateid/aggregateversion. The webhook fan-out must read them with
// both parsers it uses (ParseSource for the subscription match, inbox.Parse for the receipt) and the two must agree
// on the event's identity.
func TestLegalEventsWithCanonicalAttributesParseForFanOut(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "legal_events", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no samples: %v", err)
	}
	for _, f := range files {
		name := filepath.Base(f)
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		ev, err := ParseSource(raw)
		if err != nil {
			t.Fatalf("%s: ParseSource: %v", name, err)
		}
		if ev.EventID != m["event_id"] || ev.EventType != m["event_type"] || ev.TenantID != "tenant-1" || ev.OccurredAt.IsZero() || ev.Payload == nil {
			t.Fatalf("%s: ParseSource read %+v", name, ev)
		}
		msg, err := inbox.Parse(raw)
		if err != nil {
			t.Fatalf("%s: inbox.Parse refused a legal event: %v", name, err)
		}
		if msg.EventID != ev.EventID || msg.TenantID != ev.TenantID {
			t.Fatalf("%s: inbox identity %q/%q differs from fan-out identity %q/%q", name, msg.EventID, msg.TenantID, ev.EventID, ev.TenantID)
		}
		if msg.EventType != m["type"] || msg.AggregateID != "" || msg.AggregateVersion != nil || msg.PayloadHash != m["payloadhash"] {
			t.Fatalf("%s: inbox message %+v", name, msg)
		}
		// the webhook body is built from the legacy payload only: id and type are the legacy event_id/event_type
		body, err := Minimize(ev, []string{"x_id"}, "2026-01-01")
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(body, &out); err != nil || out["id"] != m["event_id"] || out["type"] != m["event_type"] {
			t.Fatalf("%s: webhook body %s", name, body)
		}
	}
}
