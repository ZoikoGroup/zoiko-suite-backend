package handler_test

// Regressions for the faults the 28 Dec 2026 live test of workflow-svc found.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/workflow-svc/internal/domain"
)

func definitionAt(status *string) *domain.WorkflowDefinition {
	return &domain.WorkflowDefinition{WorkflowDefinitionID: "33333333-3333-4333-8333-333333333333", WorkflowType: "PURCHASE_APPROVAL",
		Version: 1, IsActive: true, Status: status,
		StagesJSON: []byte(`[{"stage_type":"SINGLE","approver_principal_id":"approver-1"}]`)}
}

func createFromDefinitionBody(extra string) string {
	return `{"tenant_id":"` + testTenant + `","legal_entity_id":"` + testEntity + `","workflow_type":"PURCHASE_APPROVAL","workflow_definition_id":"33333333-3333-4333-8333-333333333333"` + extra + `}`
}

// A definition that is not PUBLISHED (R-001 §3.2 "no production use") never
// starts work; is_active alone used to admit drafts and rejected routes.
func TestCreate_OnlyAPublishedDefinitionStartsWork(t *testing.T) {
	for _, st := range []string{"", "DRAFT", "VALIDATION_PENDING", "VALIDATED", "APPROVAL_PENDING", "REJECTED", "SUSPENDED", "SUPERSEDED", "RETIRED"} {
		var status *string
		if st != "" {
			v := st
			status = &v
		}
		s := &stubStore{instance: readInstance(), workflowDefinition: definitionAt(status)}
		w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/workflows", "requester-1", createFromDefinitionBody(""), nil)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "workflow_definition_not_published") {
			t.Fatalf("status %q: want 409 workflow_definition_not_published, got %d: %s", st, w.Code, w.Body.String())
		}
	}
	published := "PUBLISHED"
	s := &stubStore{instance: readInstance(), workflowDefinition: definitionAt(&published)}
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/workflows", "requester-1", createFromDefinitionBody(""), nil); w.Code != http.StatusCreated {
		t.Fatalf("PUBLISHED: want 201, got %d: %s", w.Code, w.Body.String())
	}
	future := time.Now().Add(48 * time.Hour)
	def := definitionAt(&published)
	def.EffectiveFrom = &future
	s = &stubStore{instance: readInstance(), workflowDefinition: def}
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/workflows", "requester-1", createFromDefinitionBody(""), nil); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "workflow_definition_not_effective") {
		t.Fatalf("not yet effective: want 409 workflow_definition_not_effective, got %d: %s", w.Code, w.Body.String())
	}
}

// Stages sent with a definition replaced its governed route.
func TestCreate_StagesWithADefinitionAreRefused(t *testing.T) {
	published := "PUBLISHED"
	s := &stubStore{instance: readInstance(), workflowDefinition: definitionAt(&published)}
	w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/workflows", "requester-1",
		createFromDefinitionBody(`,"stages":[{"approver_principal_id":"approver-9"}]`), nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "stages_with_definition") {
		t.Fatalf("want 400 stages_with_definition, got %d: %s", w.Code, w.Body.String())
	}
}

// The escalation target decides the escalated stage: never the initiator,
// and it must hold WORKFLOW_APPROVE.
func TestCreate_EscalationTargetIsHeldToTheApproverRules(t *testing.T) {
	body := strings.TrimSuffix(validCreateBody(), "}")
	s := &stubStore{instance: readInstance()}
	w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/workflows", "requester-1", body+`,"escalation_target":"requester-1"}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "initiator_cannot_be_approver") {
		t.Fatalf("initiator as target: want 400, got %d: %s", w.Code, w.Body.String())
	}
	a := &stubAuthz{denyApprover: "outsider-1"}
	w = post(newTestRouterFull(s, &stubPublisher{}, a), "/v1/workflows", "requester-1", body+`,"escalation_target":"outsider-1"}`, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "approver_not_authorized") {
		t.Fatalf("target without WORKFLOW_APPROVE: want 403, got %d: %s", w.Code, w.Body.String())
	}
}

func TestEscalateTo_TargetMustBeAbleToDecide(t *testing.T) {
	inst := readInstance()
	s := &stubStore{findInstance: inst, escalateToInstance: inst, escalateToTransitioned: true}
	w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/workflows/"+testWorkflowID+"/escalate-to", "admin-1",
		`{"escalation_target":"requester-1","reason_code":"SLA_BREACH"}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "initiator_cannot_be_approver") {
		t.Fatalf("escalate-to the initiator: want 400, got %d: %s", w.Code, w.Body.String())
	}
	w = post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{denyApprover: "outsider-1"}), "/v1/workflows/"+testWorkflowID+"/escalate-to", "admin-1",
		`{"escalation_target":"outsider-1","reason_code":"SLA_BREACH"}`, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "approver_not_authorized") {
		t.Fatalf("escalate-to a target without WORKFLOW_APPROVE: want 403, got %d: %s", w.Code, w.Body.String())
	}
}

// Work item commands honour If-Match (they all passed version 0 before).
func TestWorkItem_IfMatchReachesTheStoreAndStaleIs412(t *testing.T) {
	item := &domain.WorkItem{WorkItemID: "44444444-4444-4444-8444-444444444444", TenantID: testTenant, State: "CLAIMED", RowVersion: 4}
	s := &stubStore{workItem: item}
	path := "/v1/work-items/" + item.WorkItemID + "/claim"
	body := `{"assignee_principal_id":"admin-1"}`
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "admin-1", body, map[string]string{"If-Match": `"v3"`}); w.Code != http.StatusOK || s.claimExpected != 3 {
		t.Fatalf("If-Match v3: want 200 with expected 3, got %d expected=%d: %s", w.Code, s.claimExpected, w.Body.String())
	}
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "admin-1", body, map[string]string{"If-Match": `"abc"`}); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed If-Match: want 400, got %d", w.Code)
	}
	s.workItemErr = domain.ErrConcurrencyConflict
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "admin-1", body, map[string]string{"If-Match": `"v1"`}); w.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: want 412, got %d", w.Code)
	}
	s.workItemErr = domain.ErrWorkItemCompletionIncomplete
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/work-items/"+item.WorkItemID+"/complete", "admin-1", `{"completion_data":{}}`, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("incomplete completion: want 400, got %d", w.Code)
	}
	s.workItemErr = domain.ErrNotWorkItemAssignee
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/work-items/"+item.WorkItemID+"/complete", "admin-1", `{"completion_data":{}}`, nil); w.Code != http.StatusForbidden {
		t.Fatalf("completing someone else's claim: want 403, got %d", w.Code)
	}
}

// A case's own ETag is a valid If-Match; a stale one is 412.
func TestCase_TransitionAcceptsItsETag(t *testing.T) {
	c := &domain.Case{CaseID: "55555555-5555-4555-8555-555555555555", TenantID: testTenant, CaseState: "TRIAGED", RowVersion: 2}
	s := &stubStore{caseTransitioned: c, caseCreated: c}
	path := "/v1/cases/" + c.CaseID + "/status"
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "admin-1", `{"case_state":"TRIAGED"}`, map[string]string{"If-Match": `"v1"`}); w.Code != http.StatusOK || s.caseTransition.ExpectedVersion != 1 {
		t.Fatalf(`If-Match "v1": want 200 with expected 1, got %d expected=%d: %s`, w.Code, s.caseTransition.ExpectedVersion, w.Body.String())
	}
	s.caseTransitionErr = domain.ErrConcurrencyConflict
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "admin-1", `{"case_state":"TRIAGED"}`, map[string]string{"If-Match": `"v1"`}); w.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: want 412, got %d", w.Code)
	}
}

// publish takes an optional body.
func TestPublishDefinition_EmptyBodyIsNotMalformed(t *testing.T) {
	status := "APPROVAL_PENDING"
	def := definitionAt(&status)
	def.RowVersion = 3
	s := &stubStore{workflowDefinition: def}
	w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/workflow-definitions/"+def.WorkflowDefinitionID+"/publish", "admin-1", "", map[string]string{"If-Match": `"v3"`})
	if w.Code == http.StatusBadRequest {
		t.Fatalf("empty publish body: got 400: %s", w.Body.String())
	}
}

// request-changes honours an If-Match the caller sends (it was ignored).
func TestRequestChanges_StaleIfMatchIs412(t *testing.T) {
	s := &stubStore{findInstance: readInstance()}
	w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), "/v1/workflows/"+testWorkflowID+"/request-changes", "approver-1",
		`{"rationale":"fix the amount"}`, map[string]string{"If-Match": `"v9"`})
	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: want 412, got %d: %s", w.Code, w.Body.String())
	}
}

// Resolving, closing or reopening a case records why; an open mandatory
// child task blocks closure (409).
func TestCase_ReasonRequiredAndClosureGate(t *testing.T) {
	c := &domain.Case{CaseID: "55555555-5555-4555-8555-555555555555", TenantID: testTenant, CaseState: "RESOLVED", RowVersion: 2}
	path := "/v1/cases/" + c.CaseID + "/status"
	for _, st := range []string{"RESOLVED", "CLOSED", "REOPENED"} {
		s := &stubStore{caseTransitioned: c, caseCreated: c}
		if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "admin-1", `{"case_state":"`+st+`"}`, nil); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "reason_required") {
			t.Fatalf("%s without a reason: want 400 reason_required, got %d: %s", st, w.Code, w.Body.String())
		}
	}
	s := &stubStore{caseTransitioned: c, caseCreated: c, caseTransitionErr: domain.ErrCaseClosureBlocked}
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "admin-1", `{"case_state":"CLOSED","reason":"done"}`, nil); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "case_closure_blocked") {
		t.Fatalf("closure with open mandatory work: want 409, got %d: %s", w.Code, w.Body.String())
	}
}
