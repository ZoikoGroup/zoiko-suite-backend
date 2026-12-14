//go:build integration

package e2e

import (
	"testing"

	"zoiko.io/workforce-console-svc/internal/domain"
)

// completeOnboarding registers an onboarding action for an employee and takes it
// through assign, start, submit and a second person's completion.
func completeOnboarding(t *testing.T, ann, bob client, ref string) string {
	t.Helper()
	status, a := ann.do("POST", "/v1/workforce/actions", map[string]any{
		"legal_entity_id": "E1", "action_type": "ONBOARDING", "source_service": "employee-master-svc",
		"source_ref": ref, "title": "New hire onboarding", "owner_role": "HR specialist",
		"employee_id": "11111111-1111-4111-8111-111111111111", "assigned_to": "ann",
	}, "reg:"+ref)
	if status != 201 {
		t.Fatalf("register: %d %v", status, a)
	}
	id := a["action_id"].(string)
	for i, step := range []struct {
		who  client
		body map[string]any
	}{
		{ann, map[string]any{"expected_version": 1, "next_state": "IN_PROGRESS"}},
		{ann, map[string]any{"expected_version": 2, "next_state": "WAITING_REVIEW", "evidence_ref": "vault:1"}},
		{bob, map[string]any{"expected_version": 3, "next_state": "COMPLETED", "reason": "verified"}},
	} {
		if status, r := step.who.do("POST", "/v1/workforce/actions/"+id+"/transition", step.body, ref+"-step"+string(rune('0'+i))); status != 200 {
			t.Fatalf("step %d: %d %v", i, status, r)
		}
	}
	return id
}

func TestHandoffJourneyOverHTTP(t *testing.T) { // J06, AT-14
	srv := boot(t, authz{
		// Asking for a handoff and answering one are separate grants: HR staff cannot answer.
		"ann|" + domain.ActionHandoffAcknowledge: true,
		"bob|" + domain.ActionHandoffAcknowledge: true,
		// The payroll service identity cannot ask for one.
		"svc-payroll|" + domain.ActionHandoffCreate: true,
		// carl holds no handoff grant at all.
		"carl|" + domain.ActionHandoffCreate: true,
	})
	ann := client{t, srv.URL, "T1", "ann"}
	bob := client{t, srv.URL, "T1", "bob"}
	carl := client{t, srv.URL, "T1", "carl"}
	payroll := client{t, srv.URL, "T1", "svc-payroll"}

	id := completeOnboarding(t, ann, bob, "emp-1")
	_, before := ann.do("GET", "/v1/workforce/actions/"+id, nil, "")
	beforeVersion := num(before["action"].(map[string]any)["row_version"])

	// An open action cannot be handed off: HR has not decided yet.
	_, open := ann.do("POST", "/v1/workforce/actions", map[string]any{
		"legal_entity_id": "E1", "action_type": "ONBOARDING", "source_service": "employee-master-svc",
		"source_ref": "emp-open", "title": "Open", "owner_role": "HR", "employee_id": "22222222-2222-4222-8222-222222222222",
	}, "reg:open")
	if status, e := ann.do("POST", "/v1/workforce/handoffs", map[string]any{"action_id": open["action_id"], "destination": "PAYROLL", "version": 1}, "ho-open"); status != 409 || e["error_code"] != "action_not_completed" {
		t.Fatalf("open action: %d %v", status, e)
	}

	// The envelope refuses a handoff without an Idempotency-Key before any logic runs.
	req := map[string]any{"action_id": id, "destination": "PAYROLL", "version": beforeVersion}
	if status, _ := ann.do("POST", "/v1/workforce/handoffs", req, ""); status != 400 {
		t.Fatalf("missing key: %d", status)
	}
	// carl lacks the create grant.
	if status, e := carl.do("POST", "/v1/workforce/handoffs", req, "ho-carl"); status != 403 || e["error_code"] != "forbidden" {
		t.Fatalf("no create grant: %d %v", status, e)
	}
	// Stale version.
	if status, e := ann.do("POST", "/v1/workforce/handoffs", map[string]any{"action_id": id, "destination": "PAYROLL", "version": beforeVersion - 1}, "ho-stale"); status != 409 || e["error_code"] != "version_conflict" {
		t.Fatalf("stale: %d %v", status, e)
	}
	// An unknown destination is refused, not dropped.
	if status, e := ann.do("POST", "/v1/workforce/handoffs", map[string]any{"action_id": id, "destination": "TIME", "version": beforeVersion}, "ho-time"); status != 400 || e["error_code"] != "invalid_destination" {
		t.Fatalf("destination: %d %v", status, e)
	}

	// Hand off: PENDING, and the same key replays it.
	status, created := ann.do("POST", "/v1/workforce/handoffs", req, "ho-1")
	if status != 201 {
		t.Fatalf("create: %d %v", status, created)
	}
	h := created["handoff"].(map[string]any)
	hid := h["handoff_id"].(string)
	if h["handoff_state"] != "PENDING" || num(h["attempts"]) != 1 {
		t.Fatalf("new handoff: %v", h)
	}
	if status, replay := ann.do("POST", "/v1/workforce/handoffs", req, "ho-1"); status != 200 || replay["replayed"] != true {
		t.Fatalf("replay: %d %v", status, replay)
	}
	if status, e := ann.do("POST", "/v1/workforce/handoffs", req, "ho-1b"); status != 409 || e["error_code"] != "handoff_exists" {
		t.Fatalf("duplicate: %d %v", status, e)
	}

	// HR staff cannot answer their own handoff, with or without the grant.
	ack := map[string]any{"expected_version": 1, "outcome": "ACCEPTED", "ack_ref": "payroll-worker-context"}
	if status, e := ann.do("POST", "/v1/workforce/handoffs/"+hid+"/acknowledge", ack, "ack-ann"); status != 403 || e["error_code"] != "forbidden" {
		t.Fatalf("HR cannot acknowledge: %d %v", status, e)
	}
	// A rejection must carry a fixed-vocabulary code, never free text.
	if status, e := payroll.do("POST", "/v1/workforce/handoffs/"+hid+"/acknowledge", map[string]any{"expected_version": 1, "outcome": "REJECTED", "reason_code": "this employee is not known"}, "ack-bad"); status != 400 || e["error_code"] != "invalid_acknowledgement" {
		t.Fatalf("free-text reason: %d %v", status, e)
	}

	// Payroll rejects. The handoff shows it; HR completion is untouched (AT-14).
	status, rej := payroll.do("POST", "/v1/workforce/handoffs/"+hid+"/acknowledge",
		map[string]any{"expected_version": 1, "outcome": "REJECTED", "reason_code": "WORKER_CONTEXT_INVALID"}, "ack-1")
	if status != 200 || rej["handoff"].(map[string]any)["handoff_state"] != "REJECTED" {
		t.Fatalf("reject: %d %v", status, rej)
	}
	_, mid := ann.do("GET", "/v1/workforce/actions/"+id, nil, "")
	m := mid["action"].(map[string]any)
	if m["action_state"] != "COMPLETED" || num(m["row_version"]) != beforeVersion {
		t.Fatalf("a downstream rejection must not change the HR action: %v", m)
	}
	status, listed := ann.do("GET", "/v1/workforce/handoffs?entity_id=E1&state=REJECTED&action_id="+id, nil, "")
	if status != 200 || len(listed["items"].([]any)) != 1 {
		t.Fatalf("list rejected: %d %v", status, listed)
	}

	// Retry (HR), then payroll accepts; the same answer sent twice records once.
	if status, e := payroll.do("POST", "/v1/workforce/handoffs/"+hid+"/retry", map[string]any{"expected_version": 2}, "retry-svc"); status != 403 {
		t.Fatalf("payroll cannot ask for a retry: %d %v", status, e)
	}
	status, retried := ann.do("POST", "/v1/workforce/handoffs/"+hid+"/retry", map[string]any{"expected_version": 2}, "retry-1")
	rh := retried["handoff"].(map[string]any)
	if status != 200 || rh["handoff_state"] != "PENDING" || num(rh["attempts"]) != 2 {
		t.Fatalf("retry: %d %v", status, retried)
	}
	accept := map[string]any{"expected_version": 3, "outcome": "ACCEPTED", "ack_ref": "payroll-worker-context"}
	status, ok1 := payroll.do("POST", "/v1/workforce/handoffs/"+hid+"/acknowledge", accept, "ack-2")
	if status != 200 || ok1["handoff"].(map[string]any)["handoff_state"] != "ACKNOWLEDGED" || ok1["replayed"] != false {
		t.Fatalf("accept: %d %v", status, ok1)
	}
	status, ok2 := payroll.do("POST", "/v1/workforce/handoffs/"+hid+"/acknowledge", accept, "ack-2")
	if status != 200 || ok2["replayed"] != true ||
		ok2["receipt"].(map[string]any)["receipt_id"] != ok1["receipt"].(map[string]any)["receipt_id"] {
		t.Fatalf("replayed ack: %d %v", status, ok2)
	}
	// Acknowledged is final.
	if status, e := payroll.do("POST", "/v1/workforce/handoffs/"+hid+"/acknowledge", map[string]any{"expected_version": 4, "outcome": "REJECTED", "reason_code": "LATE"}, "ack-3"); status != 409 || e["error_code"] != "handoff_invalid_transition" {
		t.Fatalf("answer after acknowledged: %d %v", status, e)
	}

	// The trail: requested, rejected, retried, acknowledged.
	status, audit := ann.do("GET", "/v1/workforce/handoffs/"+hid+"/audit", nil, "")
	items := audit["items"].([]any)
	want := []string{"REQUESTED", "REJECTED", "RETRIED", "ACKNOWLEDGED"}
	if status != 200 || len(items) != len(want) {
		t.Fatalf("audit: %d %v", status, audit)
	}
	for i, it := range items {
		if it.(map[string]any)["kind"] != want[i] {
			t.Fatalf("receipt %d: %v", i, it)
		}
	}

	// The HR action's own trail is exactly what it was: four receipts.
	_, hrAudit := ann.do("GET", "/v1/workforce/actions/"+id+"/audit", nil, "")
	if n := len(hrAudit["items"].([]any)); n != 4 {
		t.Fatalf("a handoff must not add HR receipts: %d", n)
	}

	// Another tenant sees nothing of it.
	other := client{t, srv.URL, "T2", "eve"}
	if status, _ := other.do("GET", "/v1/workforce/handoffs/"+hid, nil, ""); status != 404 {
		t.Fatalf("cross-tenant read: %d", status)
	}
	if status, e := other.do("POST", "/v1/workforce/handoffs/"+hid+"/acknowledge", ack, "ack-eve"); status != 404 {
		t.Fatalf("cross-tenant ack: %d %v", status, e)
	}
}

func TestHandoffRequesterCannotAnswerOwnHandoff(t *testing.T) { // separation of duties
	srv := boot(t, authz{})
	ann := client{t, srv.URL, "T1", "ann"}
	bob := client{t, srv.URL, "T1", "bob"}
	id := completeOnboarding(t, ann, bob, "emp-2")
	_, a := ann.do("GET", "/v1/workforce/actions/"+id, nil, "")
	v := num(a["action"].(map[string]any)["row_version"])
	_, c := ann.do("POST", "/v1/workforce/handoffs", map[string]any{"action_id": id, "destination": "PAYROLL", "version": v}, "ho")
	hid := c["handoff"].(map[string]any)["handoff_id"].(string)
	// ann holds every grant here (nothing is denied), yet the service still refuses her own answer.
	status, e := ann.do("POST", "/v1/workforce/handoffs/"+hid+"/acknowledge", map[string]any{"expected_version": 1, "outcome": "ACCEPTED"}, "self")
	if status != 403 || e["error_code"] != "separation_of_duties" {
		t.Fatalf("self acknowledge: %d %v", status, e)
	}
}
