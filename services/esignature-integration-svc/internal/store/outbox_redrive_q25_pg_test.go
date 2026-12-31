package store_test

import (
	"errors"
	"testing"

	"zoiko.io/esignature-integration-svc/internal/store"
)

// Q25: a BULK redrive is refused unless the unverified consumer-inbox attestation is set; everything else is unaffected.
func TestRedrive_Q25_BulkNeedsConsumerInboxAttestation(t *testing.T) {
	e := newRDEnv(t)
	ids := e.seedMany(t, 5) // direct limit 3: BULK
	off := rdPolicy
	off.ConsumerInboxConfirmed = false
	req := store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk fix", Actor: "maker"}

	// dry run is allowed whatever the flag says
	if pv, err := e.st.PreviewRedrive(e.ctx(), req, off); err != nil || pv.Mode != "BULK" {
		t.Fatalf("dry run with the flag off: %+v %v", pv, err)
	}
	// bulk request refused by default, nothing recorded
	if _, err := e.st.RequestRedrive(e.ctx(), req, off); !errors.Is(err, store.ErrRedriveConsumerInboxNotConfirmed) {
		t.Fatalf("bulk request with the flag off: %v", err)
	}
	if e.count(t, `SELECT count(*) FROM outbox_redrive_requests WHERE tenant_id = $1`, e.tenant) != 0 {
		t.Fatal("a refused bulk request was recorded")
	}
	// a direct-sized redrive is unaffected
	direct := store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, EventIDs: ids[:2]}, Reason: "direct", Actor: "maker"}
	if rd, err := e.st.RequestRedrive(e.ctx(), direct, off); err != nil || rd.Status != "EXECUTED" || rd.ConsumerInboxAttested != nil {
		t.Fatalf("direct with the flag off: %+v %v", rd, err)
	}
	// single-row requeue is unaffected
	if _, err := e.st.RequeueOutboxEvent(e.ctx(), ids[2], "fixed", "", "maker", "", off); err != nil {
		t.Fatalf("single requeue with the flag off: %v", err)
	}

	// a request that was pending before the flag was withdrawn cannot be approved without it, but can be rejected
	e2 := newRDEnv(t)
	e2.seedMany(t, 5)
	rd, err := e2.st.RequestRedrive(e2.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e2.entity}, Reason: "bulk", Actor: "maker"}, rdPolicy)
	if err != nil || rd.Mode != "BULK" {
		t.Fatalf("bulk with the flag on: %+v %v", rd, err)
	}
	if _, err := e2.st.DecideRedrive(e2.ctx(), rd.RedriveID, true, "checker", "", "", off); !errors.Is(err, store.ErrRedriveConsumerInboxNotConfirmed) {
		t.Fatalf("approval with the flag off: %v", err)
	}
	// still pending after the refusal
	if got, err := e2.st.GetRedrive(e2.ctx(), rd.RedriveID); err != nil || got.Status != "PENDING_APPROVAL" {
		t.Fatalf("a refused approval changed state: %+v %v", got, err)
	}
	got, err := e2.st.DecideRedrive(e2.ctx(), rd.RedriveID, true, "checker", "ok", "corr-q25", rdPolicy)
	if err != nil || got.Status != "EXECUTED" || got.ConsumerInboxAttested == nil || !*got.ConsumerInboxAttested {
		t.Fatalf("approval with the flag on: %+v %v", got, err)
	}
	// the attestation is in the audit event payload
	var payload string
	if err := e2.pool.QueryRow(e2.ctx(), `SELECT payload::text FROM outbox_events WHERE tenant_id = $1 AND event_type = 'outbox.redrive_executed'`, e2.tenant).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !jsonContains(payload, `"consumer_inbox_attested": true`) {
		t.Fatalf("audit event lacks the attestation: %s", payload)
	}
}

func jsonContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
