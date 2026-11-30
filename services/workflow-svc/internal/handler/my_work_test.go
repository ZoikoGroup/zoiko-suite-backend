package handler_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/workflow-svc/internal/domain"
)

// ZS-MW-TA-001 (My Work → Tasks & Approvals): GET /v1/workflows/mine lists
// the caller's own work with no tenant-wide grant, past deciders and the
// escalation owner read what they took part in, and the approver the stage
// waits on may send it back for changes.

const myWorkTenant = "11111111-1111-4111-8111-111111111111"

func mineRequest(query, principal string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v1/workflows/mine"+query, nil)
	req.Header.Set("X-Tenant-Id", myWorkTenant)
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	return req
}

func TestListMyWork_DefaultsToDecideForTheCallerWithoutAGrant(t *testing.T) {
	store := &stubStore{myWork: []*domain.MyWorkItem{{
		WorkflowInstance: pendingInstance(),
		Stages:           []*domain.WorkflowStage{{StageOrder: 1, StageType: "SINGLE", ApproverPrincipalID: "approver-1", StageStatus: "PENDING"}},
	}}}
	authz := &stubAuthz{err: domain.ErrAuthorizationDenied} // no WORKFLOW_READ anywhere
	r := newTestRouterFull(store, &stubPublisher{}, authz)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, mineRequest("", "approver-1"))

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if p := store.myWorkParams; p.View != domain.MyWorkDecide || p.PrincipalID != "approver-1" || p.TenantID != myWorkTenant || p.Limit != 100 {
		t.Fatalf("expected the caller's decide view in their tenant (limit 100), got %+v", p)
	}
	if len(authz.asked) != 0 || authz.approvals != 0 {
		t.Fatalf("the caller's own list must not ask authorization-svc, asked %v / %d approvals", authz.asked, authz.approvals)
	}
	var body struct {
		View    string           `json:"view"`
		AsOf    string           `json:"as_of"`
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.View != "decide" || body.AsOf == "" || len(body.Records) != 1 {
		t.Fatalf("expected view, as_of and one record, got %s", w.Body.String())
	}
	if body.Records[0]["workflow_instance_id"] != testWorkflowID || body.Records[0]["stages"] == nil {
		t.Fatalf("expected the instance fields inline with its stages, got %v", body.Records[0])
	}
}

func TestListMyWork_ViewsAndLimit(t *testing.T) {
	for _, view := range []string{"requested", "decided"} {
		store := &stubStore{}
		r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, mineRequest("?view="+view+"&limit=5000", "requester-1"))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d: %s", view, w.Code, w.Body.String())
		}
		if store.myWorkParams.View != view || store.myWorkParams.Limit != 200 {
			t.Fatalf("%s: expected view %s capped at 200, got %+v", view, view, store.myWorkParams)
		}
		if !bytes.Contains(w.Body.Bytes(), []byte(`"records":[]`)) {
			t.Fatalf("%s: an empty list must be [], got %s", view, w.Body.String())
		}
	}
}

func TestListMyWork_Refusals(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		principal string
		storeErr  error
		want      int
	}{
		{"unknown view", "?view=everything", "approver-1", nil, http.StatusBadRequest},
		{"no principal", "", "", nil, http.StatusUnauthorized},
		{"store down", "", "approver-1", domain.ErrStoreUnavailable, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubStore{myWorkErr: tc.storeErr}
			r := newTestRouterFull(store, &stubPublisher{}, &stubAuthz{})
			w := httptest.NewRecorder()
			r.ServeHTTP(w, mineRequest(tc.query, tc.principal))
			if w.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, w.Code, w.Body.String())
			}
		})
	}
}

func readRequest(principal string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v1/workflows/"+testWorkflowID, nil)
	req.Header.Set("X-Tenant-Id", myWorkTenant)
	req.Header.Set("X-Principal-Id", principal)
	return req
}

// A past decider and the escalation owner read without WORKFLOW_READ; a
// stranger still needs it.
func TestAuthorizeRead_PastDeciderAndEscalationOwner(t *testing.T) {
	owner := "owner-1"
	escalated := pendingInstance()
	escalated.WorkflowStatus = "ESCALATED"
	escalated.EscalationTarget = &owner

	cases := []struct {
		name      string
		instance  *domain.WorkflowInstance
		principal string
		hasActed  bool
		want      int
	}{
		{"past decider", pendingInstance(), "decider-1", true, http.StatusOK},
		{"escalation owner", escalated, "owner-1", false, http.StatusOK},
		{"stranger", pendingInstance(), "stranger-1", false, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubStore{findInstance: tc.instance, hasActed: tc.hasActed}
			authz := &stubAuthz{err: domain.ErrAuthorizationDenied}
			r := newTestRouterFull(store, &stubPublisher{}, authz)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, readRequest(tc.principal))
			if w.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, w.Code, w.Body.String())
			}
		})
	}
}

func requestChangesRequest(principal, body string) *http.Request {
	return scopedAs(httptest.NewRequest(http.MethodPost, "/v1/workflows/"+testWorkflowID+"/request-changes", bytes.NewBufferString(body)), principal)
}

func TestRequestChanges_ApproverMaySendItBack(t *testing.T) {
	store := &stubStore{
		findInstance:         pendingInstance(),
		currentStage:         &domain.WorkflowStage{StageOrder: 1, StageType: "SINGLE", ApproverPrincipalID: "approver-1", StageStatus: "PENDING"},
		currentStageApprover: true,
	}
	authz := &stubAuthz{}
	r := newTestRouterFull(store, &stubPublisher{}, authz)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, requestChangesRequest("approver-1", `{"rationale":"Attach the signed quote"}`))

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if authz.approvals != 1 || len(authz.asked) != 0 {
		t.Fatalf("expected one approval check and no WORKFLOW_ADMINISTER check, got %d approvals, asked %v", authz.approvals, authz.asked)
	}
	if authz.entities[0] != pendingInstance().LegalEntityID {
		t.Fatalf("expected the check at the workflow's entity, got %q", authz.entities[0])
	}
}

func TestRequestChanges_Refusals(t *testing.T) {
	stage := &domain.WorkflowStage{StageOrder: 1, StageType: "SINGLE", ApproverPrincipalID: "approver-1", StageStatus: "PENDING"}
	cases := []struct {
		name      string
		principal string
		body      string
		onStage   bool
		authzErr  error
		want      int
		wantAsked []string
	}{
		{"initiator", "requester-1", `{"rationale":"x"}`, false, nil, http.StatusForbidden, nil},
		{"no rationale", "approver-1", `{"rationale":"  "}`, true, nil, http.StatusBadRequest, nil},
		{"stranger needs WORKFLOW_ADMINISTER", "stranger-1", `{"rationale":"x"}`, false, domain.ErrAuthorizationDenied, http.StatusForbidden, []string{"WORKFLOW_ADMINISTER"}},
		{"approver denied falls back to WORKFLOW_ADMINISTER", "approver-1", `{"rationale":"x"}`, true, domain.ErrAuthorizationDenied, http.StatusForbidden, []string{"WORKFLOW_ADMINISTER"}},
		{"authorization-svc down fails closed", "approver-1", `{"rationale":"x"}`, true, errors.New("dial tcp: refused"), http.StatusServiceUnavailable, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubStore{
				findInstance:         pendingInstance(),
				currentStage:         stage,
				currentStageApprover: tc.onStage,
				requestChangesErr:    errors.New("request-changes reached"),
			}
			authz := &stubAuthz{err: tc.authzErr}
			r := newTestRouterFull(store, &stubPublisher{}, authz)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, requestChangesRequest(tc.principal, tc.body))
			if w.Code != tc.want {
				t.Fatalf("expected %d, got %d: %s", tc.want, w.Code, w.Body.String())
			}
			if len(authz.asked) != len(tc.wantAsked) || (len(tc.wantAsked) == 1 && authz.asked[0] != tc.wantAsked[0]) {
				t.Fatalf("expected checks %v, got %v", tc.wantAsked, authz.asked)
			}
		})
	}
}

// Reopening a REJECTED request is unchanged: WORKFLOW_ADMINISTER decides,
// whoever asks — the initiator refusal covers open workflows only.
func TestRequestChanges_RejectedReopenStillNeedsAdminister(t *testing.T) {
	rejected := pendingInstance()
	rejected.WorkflowStatus = "REJECTED"
	store := &stubStore{findInstance: rejected, currentStageApprover: true,
		currentStage: &domain.WorkflowStage{StageOrder: 1, StageType: "SINGLE", ApproverPrincipalID: "approver-1", StageStatus: "REJECTED"}}
	authz := &stubAuthz{}
	r := newTestRouterFull(store, &stubPublisher{}, authz)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, requestChangesRequest("requester-1", `{"rationale":"Resubmitting with the quote attached"}`))

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with WORKFLOW_ADMINISTER granted, got %d: %s", w.Code, w.Body.String())
	}
	if authz.approvals != 0 || len(authz.asked) != 1 || authz.asked[0] != "WORKFLOW_ADMINISTER" {
		t.Fatalf("expected only a WORKFLOW_ADMINISTER check, got %d approvals, asked %v", authz.approvals, authz.asked)
	}
}
