package events_test

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"zoiko.io/corporate-actions-svc/internal/events"
)

func TestCapTableCertificationEventsHaveCanonicalTypes(t *testing.T) {
	want := map[string]string{
		"cap_table_certification.submitted":            "com.zoikosuite.legal.cap-table-certification.submitted",
		"cap_table_certification.certified":            "com.zoikosuite.legal.cap-table-certification.certified",
		"cap_table_certification.rejected":             "com.zoikosuite.legal.cap-table-certification.rejected",
		"cap_table_certification.invalidated":          "com.zoikosuite.legal.cap-table-certification.invalidated",
		"cap_table_certification.revoked":              "com.zoikosuite.legal.cap-table-certification.revoked",
		"cap_table_certification.suspended":            "com.zoikosuite.legal.cap-table-certification.suspended",
		"cap_table_certification.revocation_requested": "com.zoikosuite.legal.cap-table-certification.revocation-requested",
	}
	if len(events.CapTableCertificationEventTypes) != len(want) {
		t.Fatalf("event list: %v", events.CapTableCertificationEventTypes)
	}
	for _, name := range events.CapTableCertificationEventTypes {
		got, ok := events.CanonicalType(name)
		if !ok || got != want[name] {
			t.Errorf("%s -> %q (%v), want %q", name, got, ok, want[name])
		}
	}
	events.SetResidencyRegion("eu-test")
	for _, name := range events.CapTableCertificationEventTypes {
		raw, err := events.BuildEnvelope(events.NewEvent("evt-1", events.PublishParams{EventType: name, ActionID: "ctc-1", TenantID: "t",
			LegalEntityID: "le-1", Payload: events.NewCapTableCertificationPayload(events.CapTableCertificationPayload{CertificationID: "ctc-1"})}))
		if err != nil || !strings.Contains(string(raw), "cap-table-certification") {
			t.Errorf("%s envelope: %v", name, err)
		}
	}
}

// The payload is a closed struct of ids, hashes, status and reason codes: no holder, quantity, evidence or free text.
func TestCapTableCertificationPayloadCarriesOnlyIdsHashesStatusAndCodes(t *testing.T) {
	p := events.NewCapTableCertificationPayload(events.CapTableCertificationPayload{CertificationID: "ctc-1", Status: "CERTIFIED", ReasonCode: events.ReasonRegisterChange})
	b, _ := json.Marshal(p)
	var m map[string]interface{}
	_ = json.Unmarshal(b, &m)
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	allowed := map[string]bool{"certification_id": true, "legal_entity_id": true, "as_of": true, "snapshot_id": true, "snapshot_content_hash": true,
		"ledger_fingerprint": true, "from_status": true, "status": true, "row_version": true, "reason_code": true, "reason_recorded": true,
		"caused_by_txn_id": true, "evidence_count": true, "holder_identity": true, "registry_acceptance": true}
	for _, k := range keys {
		if !allowed[k] {
			t.Errorf("payload member %q is not on the allow-list", k)
		}
	}
	if m["holder_identity"] != "UNVERIFIED" || m["registry_acceptance"] != "NOT_CONNECTED" {
		t.Fatalf("fixed statements: %v", m)
	}
	for _, banned := range []string{"holder", "quantity", "reason\"", "document", "evidence_id", "cap_table"} {
		if strings.Contains(strings.ReplaceAll(string(b), "holder_identity", ""), banned) {
			t.Errorf("payload mentions %q: %s", banned, b)
		}
	}
}
