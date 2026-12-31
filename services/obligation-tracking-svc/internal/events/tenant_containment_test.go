package events_test

import (
	"encoding/json"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/events"
)

// The six L21 event types each map to a canonical type owned by this service, build a valid envelope, and group under
// their own aggregate (not the per-entity switch aggregate), identified by the tenant switch id.
func TestTenantContainmentEventsAreCanonical(t *testing.T) {
	want := map[string]string{
		"tenant_containment.requested":        "com.zoikosuite.legal.obligation-tenant-containment.requested",
		"tenant_containment.engaged":          "com.zoikosuite.legal.obligation-tenant-containment.engaged",
		"tenant_containment.cancelled":        "com.zoikosuite.legal.obligation-tenant-containment.cancelled",
		"tenant_containment.reviewed":         "com.zoikosuite.legal.obligation-tenant-containment.reviewed",
		"tenant_containment.restore_approved": "com.zoikosuite.legal.obligation-tenant-containment.restore-approved",
		"tenant_containment.restored":         "com.zoikosuite.legal.obligation-tenant-containment.restored",
	}
	for legacy, canonical := range want {
		got, ok := events.CanonicalType(legacy)
		if !ok || got != canonical {
			t.Fatalf("%s -> %q (%v), want %q", legacy, got, ok, canonical)
		}
		raw, err := events.BuildEnvelope(events.NewEvent("evt-1", events.PublishParams{
			EventType: legacy, TenantID: "t1", ActorID: "a", Payload: map[string]string{"tenant_switch_id": "tcsw-1"}}))
		if err != nil {
			t.Fatalf("%s: %v", legacy, err)
		}
		var env map[string]any
		if err := json.Unmarshal(raw, &env); err != nil || env["type"] != canonical || env["event_type"] != legacy {
			t.Fatalf("%s envelope: %v %v", legacy, err, env)
		}
		// the wire names the aggregate by subject only (no aggregateid), see eventing envelope.Beside
		if env["subject"] != "urn:zoikosuite:obligation-tenant-containment:tcsw-1" {
			t.Fatalf("%s subject %v", legacy, env["subject"])
		}
	}
}
