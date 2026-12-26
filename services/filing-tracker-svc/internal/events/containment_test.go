package events

import (
	"encoding/json"
	"testing"
)

func TestContainmentEventsAreCanonical(t *testing.T) {
	SetResidencyRegion("local")
	for legacy, want := range map[string]string{
		"containment.switch.requested": "com.zoikosuite.legal.filing-containment.requested",
		"containment.switch.engaged":   "com.zoikosuite.legal.filing-containment.engaged",
		"containment.switch.cancelled": "com.zoikosuite.legal.filing-containment.cancelled",
		"containment.switch.reviewed":  "com.zoikosuite.legal.filing-containment.reviewed",
		"containment.switch.restored":  "com.zoikosuite.legal.filing-containment.restored",
	} {
		got, ok := CanonicalType(legacy)
		if !ok || got != want {
			t.Errorf("%s -> %q (known %v), want %s", legacy, got, ok, want)
		}
		raw, err := json.Marshal(Canonical(NewContainmentEvent("evt-1", legacy, "csw-9", "", "t1", "le-1", "actor", "corr", map[string]string{"k": "v"})))
		if err != nil {
			t.Fatalf("%s: %v", legacy, err)
		}
		var env map[string]any
		_ = json.Unmarshal(raw, &env)
		if env["event_type"] != legacy {
			t.Errorf("%s: legacy event_type not kept: %v", legacy, env["event_type"])
		}
		if string(raw) == "" || !contains(string(raw), `"subject":"urn:zoikosuite:filing-containment:csw-9"`) {
			t.Errorf("%s: the canonical aggregate id is not the switch id: %s", legacy, raw)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// The six L21 event types each map to a canonical type owned by this service and group under the tenant aggregate (not the
// per-entity switch aggregate).
func TestTenantContainmentEventsAreCanonical(t *testing.T) {
	SetResidencyRegion("local")
	for legacy, canonical := range map[string]string{
		"tenant_containment.requested":        "com.zoikosuite.legal.filing-tenant-containment.requested",
		"tenant_containment.engaged":          "com.zoikosuite.legal.filing-tenant-containment.engaged",
		"tenant_containment.cancelled":        "com.zoikosuite.legal.filing-tenant-containment.cancelled",
		"tenant_containment.reviewed":         "com.zoikosuite.legal.filing-tenant-containment.reviewed",
		"tenant_containment.restore_approved": "com.zoikosuite.legal.filing-tenant-containment.restore-approved",
		"tenant_containment.restored":         "com.zoikosuite.legal.filing-tenant-containment.restored",
	} {
		got, ok := CanonicalType(legacy)
		if !ok || got != canonical {
			t.Fatalf("%s -> %q (%v), want %q", legacy, got, ok, canonical)
		}
		raw, err := BuildEnvelope(NewContainmentEvent("evt-1", legacy, "", "tcsw-1", "t1", "", "a", "", map[string]string{"k": "v"}))
		if err != nil {
			t.Fatalf("%s: %v", legacy, err)
		}
		var env map[string]any
		if err := json.Unmarshal(raw, &env); err != nil || env["type"] != canonical || env["event_type"] != legacy {
			t.Fatalf("%s envelope: %v %v", legacy, err, env)
		}
		if env["subject"] != "urn:zoikosuite:filing-tenant-containment:tcsw-1" {
			t.Fatalf("%s: aggregate id is not the tenant switch id: %v", legacy, env["subject"])
		}
		if _, has := env["legal_entity_id"]; has {
			t.Fatalf("%s: a tenant-wide event carries a legal entity", legacy)
		}
	}
}
