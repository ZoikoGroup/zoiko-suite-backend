package handler_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/workflow-svc/internal/domain"
)

const (
	opEntity  = "22222222-2222-4222-8222-222222222222"
	opSession = "33333333-3333-4333-8333-333333333333"
	opActorID = "44444444-4444-4444-8444-444444444444"
)

func openInstance() *domain.WorkflowInstance {
	return &domain.WorkflowInstance{
		WorkflowInstanceID: testWorkflowID, TenantID: "11111111-1111-4111-8111-111111111111",
		LegalEntityID: opEntity, WorkflowType: "PURCHASE_APPROVAL", WorkflowStatus: "PENDING",
		InitiatedBy: "requester-1", CurrentStage: 1, RowVersion: 1,
	}
}

func opPost(path, principal, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return scopedAs(req, principal)
}

// ── operator actions ────────────────────────────────────────────────────────

func TestCreateOperatorAction_AdministersAtTheInstanceEntity(t *testing.T) {
	id := testWorkflowID
	store := &stubStore{findInstance: openInstance(), operatorAction: &domain.OperatorAction{
		OperatorActionID: "55555555-5555-4555-8555-555555555555", WorkflowInstanceID: &id, Kind: domain.OperatorActionForceEscalate,
		Status: domain.OperatorActionStatusPending, RequiresApproval: true, RowVersion: 1,
	}}
	authz := &stubAuthz{}
	r := newTestRouterFull(store, &stubPublisher{}, authz)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, opPost("/v1/operator-actions", "ops-1", `{"kind":"force_escalate","workflow_instance_id":"`+testWorkflowID+`","reason":"approver on leave"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if len(authz.asked) != 1 || authz.asked[0] != "WORKFLOW_ADMINISTER" || authz.entities[0] != opEntity {
		t.Fatalf("expected WORKFLOW_ADMINISTER at the instance's entity, asked %v at %v", authz.asked, authz.entities)
	}
	p := store.operatorCreateParams
	if p == nil || p.Kind != domain.OperatorActionForceEscalate || p.Reason != "approver on leave" || p.Authority.AccessDecisionID == "" {
		t.Fatalf("store got %+v", p)
	}
}

func TestCreateOperatorAction_RefusesMissingReasonKindAndTarget(t *testing.T) {
	for name, body := range map[string]string{
		"no reason":        `{"kind":"RETRY_TIMER","workflow_instance_id":"` + testWorkflowID + `","reason":"  "}`,
		"unknown kind":     `{"kind":"DELETE_EVERYTHING","workflow_instance_id":"` + testWorkflowID + `","reason":"x"}`,
		"no instance":      `{"kind":"RETRY_TIMER","reason":"x"}`,
		"no outbox event":  `{"kind":"REQUEUE_PARKED_EVENT","reason":"x"}`,
		"unknown field":    `{"kind":"RETRY_TIMER","workflow_instance_id":"` + testWorkflowID + `","reason":"x","force":true}`,
		"instance not uid": `{"kind":"RETRY_TIMER","workflow_instance_id":"abc","reason":"x"}`,
	} {
		t.Run(name, func(t *testing.T) {
			store := &stubStore{findInstance: openInstance()}
			authz := &stubAuthz{}
			w := httptest.NewRecorder()
			newTestRouterFull(store, &stubPublisher{}, authz).ServeHTTP(w, opPost("/v1/operator-actions", "ops-1", body))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
			}
			if store.operatorCreateParams != nil {
				t.Fatal("the store was reached")
			}
		})
	}
}

func TestCreateOperatorAction_RequeueIsPlatformScoped(t *testing.T) {
	ev := "66666666-6666-4666-8666-666666666666"
	store := &stubStore{operatorAction: &domain.OperatorAction{OperatorActionID: "55555555-5555-4555-8555-555555555555", OutboxEventID: &ev,
		Kind: domain.OperatorActionRequeueParkedEvent, Status: domain.OperatorActionStatusExecuted, RowVersion: 2}}
	authz := &stubAuthz{}
	w := httptest.NewRecorder()
	newTestRouterFull(store, &stubPublisher{}, authz).ServeHTTP(w, opPost("/v1/operator-actions", "ops-1",
		`{"kind":"REQUEUE_PARKED_EVENT","outbox_event_id":"`+ev+`","reason":"notification-svc back up"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	if authz.entities[0] != "PLATFORM" {
		t.Fatalf("an outbox event has no instance: expected the platform scope, got %v", authz.entities)
	}
}

func TestCreateOperatorAction_DeniedNeverReachesTheStore(t *testing.T) {
	store := &stubStore{findInstance: openInstance()}
	w := httptest.NewRecorder()
	newTestRouterFull(store, &stubPublisher{}, &stubAuthz{err: domain.ErrAuthorizationDenied}).ServeHTTP(w,
		opPost("/v1/operator-actions", "ops-1", `{"kind":"FORCE_EXPIRE","workflow_instance_id":"`+testWorkflowID+`","reason":"x"}`))
	if w.Code != http.StatusForbidden || store.operatorCreateParams != nil {
		t.Fatalf("expected 403 before the store, got %d (store reached: %v)", w.Code, store.operatorCreateParams != nil)
	}
}

func TestApproveOperatorAction_RequesterIsRefusedBeforeAuthorization(t *testing.T) {
	id := testWorkflowID
	store := &stubStore{findInstance: openInstance(), operatorAction: &domain.OperatorAction{
		OperatorActionID: "55555555-5555-4555-8555-555555555555", WorkflowInstanceID: &id, Kind: domain.OperatorActionForceExpire,
		Status: domain.OperatorActionStatusPending, RequestedBy: "ops-1", RowVersion: 1}}
	authz := &stubAuthz{}
	w := httptest.NewRecorder()
	newTestRouterFull(store, &stubPublisher{}, authz).ServeHTTP(w, opPost("/v1/operator-actions/55555555-5555-4555-8555-555555555555/approve", "ops-1", ""))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "requester_cannot_approve") {
		t.Fatalf("expected 403 requester_cannot_approve, got %d: %s", w.Code, w.Body.String())
	}
	if len(authz.asked) != 0 {
		t.Fatalf("authorization was asked: %v", authz.asked)
	}
}

func TestApproveOperatorAction_SecondPersonAndStoreErrors(t *testing.T) {
	id := testWorkflowID
	base := func() *domain.OperatorAction {
		return &domain.OperatorAction{OperatorActionID: "55555555-5555-4555-8555-555555555555", WorkflowInstanceID: &id,
			Kind: domain.OperatorActionForceExpire, Status: domain.OperatorActionStatusPending, RequestedBy: "ops-1", RowVersion: 1}
	}
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"executes":    {nil, http.StatusOK},
		"not pending": {domain.ErrOperatorActionNotPending, http.StatusConflict},
		"closed":      {domain.ErrInvalidTransition, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			store := &stubStore{findInstance: openInstance(), operatorAction: base(), operatorApproveErr: tc.err}
			r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})
			w := httptest.NewRecorder()
			r.ServeHTTP(w, opPost("/v1/operator-actions/55555555-5555-4555-8555-555555555555/approve", "ops-2", ""))
			if w.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, w.Code, w.Body.String())
			}
		})
	}
}

func TestRejectOperatorAction_NeedsAReason(t *testing.T) {
	store := &stubStore{operatorAction: &domain.OperatorAction{OperatorActionID: "55555555-5555-4555-8555-555555555555", RowVersion: 1}}
	w := httptest.NewRecorder()
	newTestRouterFull(store, &stubPublisher{}, &stubAuthz{}).ServeHTTP(w, opPost("/v1/operator-actions/55555555-5555-4555-8555-555555555555/reject", "ops-2", `{"reason":""}`))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestListOperatorActions_ValidatesFilters(t *testing.T) {
	store := &stubStore{operatorAction: &domain.OperatorAction{OperatorActionID: "55555555-5555-4555-8555-555555555555", Kind: domain.OperatorActionRetryTimer}}
	r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})
	for q, want := range map[string]int{"": 200, "?status=pending": 200, "?status=DONE": 400, "?kind=NUKE": 400, "?cursor=not-a-cursor": 400, "?workflow_instance_id=x": 400} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, scopedAs(httptest.NewRequest(http.MethodGet, "/v1/operator-actions"+q, nil), "ops-1"))
		if w.Code != want {
			t.Errorf("%q: expected %d, got %d: %s", q, want, w.Code, w.Body.String())
		}
	}
}

func TestListParkedOutboxEvents_IsAdministrative(t *testing.T) {
	store := &stubStore{parkedEvents: []*domain.ParkedOutboxEvent{{OutboxEventID: "66666666-6666-4666-8666-666666666666", EventType: "workflow.completed", PublishAttempts: 200}}}
	authz := &stubAuthz{}
	w := httptest.NewRecorder()
	newTestRouterFull(store, &stubPublisher{}, authz).ServeHTTP(w, scopedAs(httptest.NewRequest(http.MethodGet, "/v1/outbox/parked", nil), "ops-1"))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if len(authz.asked) != 1 || authz.asked[0] != "WORKFLOW_ADMINISTER" {
		t.Fatalf("expected WORKFLOW_ADMINISTER, asked %v", authz.asked)
	}
	var got struct {
		Records []domain.ParkedOutboxEvent `json:"records"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Records) != 1 || got.Records[0].PublishAttempts != 200 {
		t.Fatalf("records: %+v", got.Records)
	}
}

// ── emergency approval ──────────────────────────────────────────────────────

func emergencyBody(conditions string) string {
	return `{"break_glass_session_id":"` + opSession + `","reason_code":"supplier_outage","rationale":"plant stops tonight","conditions":` + conditions + `}`
}

func TestEmergencyApprove_UnderTheNamedSession(t *testing.T) {
	store := &stubStore{findInstance: openInstance(),
		emergencyApproval: &domain.EmergencyApproval{EmergencyApprovalID: "77777777-7777-4777-8777-777777777777"},
		emergencyInstance: &domain.WorkflowInstance{WorkflowInstanceID: testWorkflowID, WorkflowStatus: "APPROVED", RowVersion: 4}}
	authz := &stubAuthz{}
	w := httptest.NewRecorder()
	newTestRouterFull(store, &stubPublisher{}, authz).ServeHTTP(w, opPost("/v1/workflows/"+testWorkflowID+"/emergency-approve", opActorID, emergencyBody(`["timing","TIMING"]`)))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if len(authz.emergencySessions) != 1 || authz.emergencySessions[0] != opSession || authz.asked[0] != "WORKFLOW_APPROVE" {
		t.Fatalf("expected WORKFLOW_APPROVE under %s, got %v / %v", opSession, authz.asked, authz.emergencySessions)
	}
	p := store.emergencyCreateParams
	if p == nil || len(p.Conditions) != 1 || p.Conditions[0] != domain.EmergencyConditionTiming || p.ReasonCode != "SUPPLIER_OUTAGE" {
		t.Fatalf("store got %+v", p)
	}
	if p.IncidentRef == nil || *p.IncidentRef != "INC-1" {
		t.Fatalf("the incident of the break-glass basis is recorded when none is given: %v", p.IncidentRef)
	}
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got["decision_id"] == "" || got["emergency_approval"] == nil {
		t.Fatalf("response: %v", got)
	}
}

func TestEmergencyApprove_AStandingGrantIsNotABreakGlassGrant(t *testing.T) {
	store := &stubStore{findInstance: openInstance()}
	authz := &stubAuthz{emergencyBasis: "role:WORKFLOW_APPROVER"}
	w := httptest.NewRecorder()
	newTestRouterFull(store, &stubPublisher{}, authz).ServeHTTP(w, opPost("/v1/workflows/"+testWorkflowID+"/emergency-approve", opActorID, emergencyBody(`["TIMING"]`)))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "break_glass_session_required") {
		t.Fatalf("expected 403 break_glass_session_required, got %d: %s", w.Code, w.Body.String())
	}
	if store.emergencyCreateParams != nil {
		t.Fatal("the store was reached")
	}
}

func TestEmergencyApprove_AnotherSessionsBasisIsRefused(t *testing.T) {
	store := &stubStore{findInstance: openInstance()}
	authz := &stubAuthz{emergencyBasis: "break_glass:session=99999999-9999-4999-8999-999999999999:incident=INC-9"}
	w := httptest.NewRecorder()
	newTestRouterFull(store, &stubPublisher{}, authz).ServeHTTP(w, opPost("/v1/workflows/"+testWorkflowID+"/emergency-approve", opActorID, emergencyBody(`["TIMING"]`)))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", w.Code)
	}
}

func TestEmergencyApprove_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		principal, body string
		authzErr        error
		want            int
	}{
		"no session":        {opActorID, `{"reason_code":"x","rationale":"y","conditions":["TIMING"]}`, nil, 400},
		"no rationale":      {opActorID, `{"break_glass_session_id":"` + opSession + `","reason_code":"x","conditions":["TIMING"]}`, nil, 400},
		"no conditions":     {opActorID, emergencyBody(`[]`), nil, 400},
		"bad condition":     {opActorID, emergencyBody(`["AUTHORITY"]`), nil, 400},
		"initiator":         {"requester-1", emergencyBody(`["TIMING"]`), nil, 403},
		"service account":   {"svc-payments", emergencyBody(`["TIMING"]`), nil, 403},
		"denied":            {opActorID, emergencyBody(`["TIMING"]`), domain.ErrAuthorizationDenied, 403},
		"authz unavailable": {opActorID, emergencyBody(`["TIMING"]`), errors.New("down"), 503},
	} {
		t.Run(name, func(t *testing.T) {
			store := &stubStore{findInstance: openInstance()}
			w := httptest.NewRecorder()
			newTestRouterFull(store, &stubPublisher{}, &stubAuthz{err: tc.authzErr}).ServeHTTP(w,
				opPost("/v1/workflows/"+testWorkflowID+"/emergency-approve", tc.principal, tc.body))
			if w.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, w.Code, w.Body.String())
			}
			if store.emergencyCreateParams != nil {
				t.Fatal("the store was reached")
			}
		})
	}
}

func TestEmergencyApprove_StoreRefusalsMapToConflict(t *testing.T) {
	for _, err := range []error{domain.ErrEmergencyNotAllowed, domain.ErrAlreadyDecided, domain.ErrInvalidTransition} {
		store := &stubStore{findInstance: openInstance(), emergencyApprovalErr: err}
		w := httptest.NewRecorder()
		newTestRouterFull(store, &stubPublisher{}, &stubAuthz{}).ServeHTTP(w, opPost("/v1/workflows/"+testWorkflowID+"/emergency-approve", opActorID, emergencyBody(`["QUORUM"]`)))
		if w.Code != http.StatusConflict {
			t.Errorf("%v: expected 409, got %d", err, w.Code)
		}
	}
}

func TestCreateWorkflowDefinition_EmergencySettingsAreValidated(t *testing.T) {
	for name, tc := range map[string]struct {
		extra string
		want  int
	}{
		"allowed without conditions": {`,"emergency_allowed":true`, http.StatusBadRequest},
		"unknown condition":          {`,"emergency_allowed":true,"emergency_conditions":["AUTHORITY"]`, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"tenant_id":"11111111-1111-4111-8111-111111111111","workflow_type":"PURCHASE_APPROVAL","version":1,"stages_json":"W10="` + tc.extra + `}`
			w := httptest.NewRecorder()
			newTestRouterFull(&stubStore{}, &stubPublisher{}, &stubAuthz{}).ServeHTTP(w, opPost("/v1/workflow-definitions", "author-1", body))
			if w.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, w.Code, w.Body.String())
			}
		})
	}
}
