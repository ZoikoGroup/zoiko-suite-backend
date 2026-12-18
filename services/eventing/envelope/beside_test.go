package envelope

import (
	"encoding/json"
	"reflect"
	"testing"
)

func besideSpec() Spec {
	return Spec{Type: "com.zoikosuite.legal.contract.drafted", Service: "contract-lifecycle-svc", SchemaVersion: "1.0.0",
		ResidencyRegion: "uk", Classification: Confidential, AggregateType: "contract", AggregateID: "c-1"}
}

func TestBesideKeepsEveryLegacyMemberAndAddsCanonicalOnes(t *testing.T) {
	legacy := []byte(`{"event_id":"evt-1","event_type":"contract.created","event_version":"1.0","schema_version":"1.0",
		"contract_id":"c-1","tenant_id":"t-1","occurred_at":"2026-03-01T10:00:00Z","payload":{"b":2,"a":"x"}}`)
	out, err := Beside(legacy, besideSpec())
	if err != nil {
		t.Fatal(err)
	}
	var old, got map[string]any
	_ = json.Unmarshal(legacy, &old)
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	for k, v := range old {
		if !reflect.DeepEqual(got[k], v) {
			t.Errorf("legacy member %s changed: %v -> %v", k, v, got[k])
		}
	}
	if got["type"] != "com.zoikosuite.legal.contract.drafted" || got["id"] != "evt-1" || got["tenantid"] != "t-1" ||
		got["subject"] != "urn:zoikosuite:contract:c-1" || got["time"] != "2026-03-01T10:00:00Z" {
		t.Errorf("canonical attributes: %s", out)
	}
	if _, ok := got["aggregateid"]; ok {
		t.Error("aggregateid must be absent without an aggregate version")
	}

	// payloadhash verifies against data, also after a JSONB-style re-ordering.
	for _, delivered := range [][]byte{out, Reseal([]byte(`{"specversion":"1.0", "data": {"a": "x", "b": 2}, "payloadhash":"sha256:stale"}`))} {
		var w struct {
			Data json.RawMessage `json:"data"`
			Hash string          `json:"payloadhash"`
		}
		if err := json.Unmarshal(delivered, &w); err != nil {
			t.Fatal(err)
		}
		if w.Hash != PayloadHash(w.Data) {
			t.Errorf("payloadhash does not cover data: %s", delivered)
		}
	}
}

func TestResealLeavesALegacyRowAlone(t *testing.T) {
	legacy := []byte(`{"event_type":"contract.created", "payload":{}}`)
	if got := Reseal(legacy); string(got) != string(legacy) {
		t.Fatalf("changed: %s", got)
	}
}
