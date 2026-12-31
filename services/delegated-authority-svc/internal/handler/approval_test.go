package handler_test

// Approval-bound delegation (DA-4, 30 Dec 2026): a grant of an action type in
// APPROVAL_BOUND_ACTIONS is PROPOSED at creation, its approval is opened in
// workflow-svc, and activation verifies that approval.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/delegated-authority-svc/internal/domain"
	"zoiko.io/delegated-authority-svc/internal/events"
	"zoiko.io/delegated-authority-svc/internal/handler"
	"zoiko.io/delegated-authority-svc/internal/middleware"
)

const (
	boundAction = "PAYMENT_RELEASE"
	approverA   = "approver-a"
)

// stubWorkflow is workflow-svc: it remembers the approvals it opened and
// answers reads from a table the test fills in.
type stubWorkflow struct {
	opened    []string // "subject|approver"
	answers   map[string]*domain.WorkflowApproval
	openErr   error
	getErr    error
	nextIDGen func() string
}

func newStubWorkflow() *stubWorkflow {
	return &stubWorkflow{answers: map[string]*domain.WorkflowApproval{}, nextIDGen: uuid.NewString}
}

func (w *stubWorkflow) OpenApproval(_ context.Context, d *domain.DelegationGrant, approverID, _ string) (string, error) {
	if w.openErr != nil {
		return "", w.openErr
	}
	id := w.nextIDGen()
	w.opened = append(w.opened, d.DelegationID+"|"+approverID)
	w.answers[id] = &domain.WorkflowApproval{WorkflowID: id, Status: "PENDING", SubjectType: handler.ApprovalSubjectType, SubjectID: d.DelegationID}
	return id, nil
}

func (w *stubWorkflow) GetApproval(_ context.Context, id string) (*domain.WorkflowApproval, error) {
	if w.getErr != nil {
		return nil, w.getErr
	}
	a, ok := w.answers[id]
	if !ok {
		return nil, fmt.Errorf("%w: no such approval", domain.ErrApprovalNotValid)
	}
	cp := *a
	return &cp, nil
}

func newBoundRouter(s *stubStore, authz *stubAuthZ, wf handler.WorkflowClient) chi.Router {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(middleware.WithTenant(req.Context(), "tenant-abc")))
		})
	})
	h := handler.New(s, authz, newStubSoD(), zap.NewNop(), nil).WithApprovalBinding([]string{" " + boundAction + " ", "", "CONTRACT_ACTIVATE"}, wf)
	handler.RegisterRoutes(r, h)
	return r
}

func boundBody(action string) map[string]any {
	b := delegationBody("delegator-1", uuid.NewString(), time.Now().Add(-time.Minute), time.Now().Add(48*time.Hour))
	b["action_type"] = action
	return b
}

func createBound(t *testing.T, r chi.Router) domain.DelegationGrant {
	t.Helper()
	rr := doReq(r, http.MethodPost, "/v1/delegations/", boundBody(boundAction), "delegator-1", "")
	if rr.Code != http.StatusCreated {
		t.Fatalf("create bound: %d %s", rr.Code, rr.Body.String())
	}
	return decodeGrant(t, rr)
}

func requestApproval(r chi.Router, g domain.DelegationGrant, caller, approver string) (int, string, domain.DelegationGrant) {
	rr := doReq(r, http.MethodPost, fmt.Sprintf("/v1/delegations/%s/request-approval?expected_version=%d", g.DelegationID, g.Version),
		map[string]any{"approver_principal_id": approver, "reason": "needs a second approver"}, caller, "")
	var out domain.DelegationGrant
	var p struct {
		Code string `json:"code"`
	}
	raw := rr.Body.Bytes()
	_ = json.Unmarshal(raw, &out)
	_ = json.Unmarshal(raw, &p)
	return rr.Code, p.Code, out
}

func activate(r chi.Router, g domain.DelegationGrant, caller string) (int, string, domain.DelegationGrant) {
	rr := doReq(r, http.MethodPost, fmt.Sprintf("/v1/delegations/%s/activate?expected_version=%d", g.DelegationID, g.Version), nil, caller, "")
	var out domain.DelegationGrant
	var p struct {
		Code string `json:"code"`
	}
	raw := rr.Body.Bytes()
	_ = json.Unmarshal(raw, &out)
	_ = json.Unmarshal(raw, &p)
	return rr.Code, p.Code, out
}

func TestApproval_PolicyRouteNamesTheBoundActions(t *testing.T) {
	r := newBoundRouter(newStubStore(), &stubAuthZ{}, newStubWorkflow())
	rr := doReq(r, http.MethodGet, "/v1/iam/delegations/approval-policy", nil, "anyone", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("policy: %d %s", rr.Code, rr.Body.String())
	}
	var p domain.ApprovalPolicy
	_ = json.NewDecoder(rr.Body).Decode(&p)
	if fmt.Sprint(p.ApprovalBoundActions) != "[CONTRACT_ACTIVATE PAYMENT_RELEASE]" || !p.WorkflowAvailable || p.WorkflowType != "DELEGATION_APPROVAL" || p.ApproverRule == "" {
		t.Fatalf("policy = %+v", p)
	}
	if rr := doReq(r, http.MethodGet, "/v1/delegations/approval-policy", nil, "", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("policy without identity: %d", rr.Code)
	}
}

// The delegator's own grant of a bound action is not ACTIVE on their word:
// PROPOSED, workflow_bound, and nothing published.
func TestApproval_BoundCreateIsProposedEvenForTheDelegator(t *testing.T) {
	s := newStubStore()
	r := newBoundRouter(s, &stubAuthZ{}, newStubWorkflow())
	g := createBound(t, r)
	if g.Status != domain.DelegationStatusProposed || !g.WorkflowBound || g.ApprovalMethod != nil {
		t.Fatalf("bound create = %s bound=%v method=%v", g.Status, g.WorkflowBound, g.ApprovalMethod)
	}
	if n := s.countEvents(events.EventDelegated); n != 0 {
		t.Fatalf("a PROPOSED bound grant published %d authority.delegated", n)
	}
	// An unbound action is unchanged: the delegator's grant is ACTIVE at once.
	rr := doReq(r, http.MethodPost, "/v1/delegations/", boundBody("PO_ISSUE"), "delegator-1", "")
	if u := decodeGrant(t, rr); u.Status != domain.DelegationStatusActive || u.WorkflowBound {
		t.Fatalf("unbound create = %s bound=%v", u.Status, u.WorkflowBound)
	}
}

func TestApproval_ActivationWithoutWorkflowIsRefusedAndRecorded(t *testing.T) {
	s := newStubStore()
	r := newBoundRouter(s, &stubAuthZ{}, newStubWorkflow())
	g := createBound(t, r)
	code, pc, _ := activate(r, g, "delegator-1")
	if code != http.StatusForbidden || pc != "workflow_approval_required" {
		t.Fatalf("delegator activating a bound grant without approval: %d %s", code, pc)
	}
	if len(s.refusals) == 0 || s.refusals[len(s.refusals)-1] != "workflow_approval_required" {
		t.Fatalf("refusal not recorded: %v", s.refusals)
	}
	// An administrator cannot stand in for the workflow either.
	if code, pc, _ := activate(r, g, "admin-x"); code != http.StatusForbidden || pc != "workflow_approval_required" {
		t.Fatalf("administrator activating a bound grant: %d %s", code, pc)
	}
}

func TestApproval_RequestApprovalRules(t *testing.T) {
	s := newStubStore()
	wf := newStubWorkflow()
	authz := &stubAuthZ{}
	r := newBoundRouter(s, authz, wf)
	g := createBound(t, r)

	for _, tc := range []struct {
		name, caller, approver string
		status                 int
		code                   string
	}{
		{"approver is the delegator", "delegator-1", "delegator-1", http.StatusBadRequest, "approver_not_independent"},
		{"approver is the delegate", "delegator-1", "delegate-1", http.StatusBadRequest, "approver_not_independent"},
		{"the delegate asks", "delegate-1", approverA, http.StatusForbidden, "approval_not_segregated"},
	} {
		if code, pc, _ := requestApproval(r, g, tc.caller, tc.approver); code != tc.status || pc != tc.code {
			t.Errorf("%s: %d %s, want %d %s", tc.name, code, pc, tc.status, tc.code)
		}
	}
	if code, pc, _ := requestApproval(r, g, "delegator-1", ""); code != http.StatusBadRequest || pc != "missing_fields" {
		t.Errorf("no approver: %d %s", code, pc)
	}

	// Seniority: an approver who does not hold the action is refused up front.
	authz.delegatorDenied = "junior"
	if code, pc, _ := requestApproval(r, g, "delegator-1", "junior"); code != http.StatusUnprocessableEntity || pc != "approver_lacks_authority" {
		t.Errorf("approver without the action: %d %s", code, pc)
	}
	authz.delegatorDenied = ""
	if len(wf.opened) != 0 {
		t.Fatalf("a refused request opened a workflow: %v", wf.opened)
	}

	code, _, g2 := requestApproval(r, g, "delegator-1", approverA)
	if code != http.StatusOK || g2.ApprovalWorkflowID == nil || *g2.ApprovalWorkflowApproverID != approverA ||
		g2.Status != domain.DelegationStatusProposed || g2.Version != g.Version+1 {
		t.Fatalf("request approval: %d %+v", code, g2)
	}
	if len(wf.opened) != 1 || wf.opened[0] != g.DelegationID+"|"+approverA {
		t.Fatalf("workflow opened = %v", wf.opened)
	}
	// One open approval at a time.
	if code, pc, _ := requestApproval(r, g2, "delegator-1", "approver-b"); code != http.StatusConflict || pc != "approval_already_requested" {
		t.Fatalf("second request while pending: %d %s", code, pc)
	}
	// A rejected approval may be replaced.
	wf.answers[*g2.ApprovalWorkflowID].Status = "REJECTED"
	code, _, g3 := requestApproval(r, g2, "delegator-1", "approver-b")
	if code != http.StatusOK || *g3.ApprovalWorkflowID == *g2.ApprovalWorkflowID {
		t.Fatalf("replace a rejected approval: %d %+v", code, g3)
	}

	// An unbound grant has no workflow approval.
	rr := doReq(r, http.MethodPost, "/v1/delegations/", map[string]any{
		"legal_entity_id": "le-us", "delegator_principal_id": "delegator-1", "delegate_principal_id": "delegate-2",
		"action_type": "PO_ISSUE", "effective_from": time.Now(), "effective_to": time.Now().Add(time.Hour),
		"correlation_id": uuid.NewString(), "reason": "x", "propose": true}, "delegator-1", "")
	u := decodeGrant(t, rr)
	if code, pc, _ := requestApproval(r, u, "delegator-1", approverA); code != http.StatusConflict || pc != "not_approval_bound" {
		t.Fatalf("unbound grant: %d %s", code, pc)
	}
}

func TestApproval_RequestFailsClosedWithoutWorkflowService(t *testing.T) {
	s := newStubStore()
	r := newBoundRouter(s, &stubAuthZ{}, nil)
	g := createBound(t, r)
	if code, pc, _ := requestApproval(r, g, "delegator-1", approverA); code != http.StatusServiceUnavailable || pc != "approval_service_unavailable" {
		t.Fatalf("no workflow-svc: %d %s", code, pc)
	}
	wf := newStubWorkflow()
	wf.openErr = fmt.Errorf("%w: approver_not_authorized", domain.ErrApprovalNotValid)
	r = newBoundRouter(s, &stubAuthZ{}, wf)
	if code, pc, _ := requestApproval(r, g, "delegator-1", approverA); code != http.StatusUnprocessableEntity || pc != "workflow_refused" {
		t.Fatalf("workflow-svc refusal: %d %s", code, pc)
	}
}

func TestApproval_ActivationVerifiesTheWorkflow(t *testing.T) {
	s := newStubStore()
	wf := newStubWorkflow()
	authz := &stubAuthZ{}
	r := newBoundRouter(s, authz, wf)
	g := createBound(t, r)
	_, _, g = requestApproval(r, g, "delegator-1", approverA)
	ans := wf.answers[*g.ApprovalWorkflowID]

	refused := func(name string) {
		t.Helper()
		before := len(s.refusals)
		if code, pc, _ := activate(r, g, "delegator-1"); code != http.StatusForbidden || pc != "approval_not_valid" {
			t.Fatalf("%s: %d %s, want 403 approval_not_valid", name, code, pc)
		}
		if len(s.refusals) != before+1 || s.refusals[len(s.refusals)-1] != "approval_not_valid" {
			t.Fatalf("%s: refusal not recorded: %v", name, s.refusals)
		}
	}
	refused("pending approval")

	ans.Status, ans.Deciders = "APPROVED", []string{approverA}
	ans.SubjectID = uuid.NewString()
	refused("approval of another delegation")
	ans.SubjectID = g.DelegationID

	ans.Deciders = []string{"delegator-1"}
	refused("decided by the delegator")
	ans.Deciders = []string{"delegate-1"}
	refused("decided by the delegate")
	ans.Deciders = nil
	refused("no decision recorded")

	ans.Deciders = []string{approverA}
	authz.delegatorDenied = approverA
	refused("decider without the action in their own right")
	authz.delegatorDenied = ""

	if code, pc, _ := activate(r, g, "delegate-1"); code != http.StatusForbidden || pc != "approval_not_segregated" {
		t.Fatalf("the delegate activating: %d %s", code, pc)
	}

	code, _, out := activate(r, g, "delegator-1")
	if code != http.StatusOK || out.Status != domain.DelegationStatusActive || out.ApprovalMethod == nil ||
		*out.ApprovalMethod != domain.ApprovalWorkflow || *out.ApprovedByPrincipalID != approverA {
		t.Fatalf("valid approval: %d %+v", code, out)
	}
	if n := s.countEvents(events.EventDelegated); n != 1 {
		t.Fatalf("authority.delegated published %d times", n)
	}
}

func TestApproval_ActivationFailsClosedWhenWorkflowCannotAnswer(t *testing.T) {
	s := newStubStore()
	wf := newStubWorkflow()
	r := newBoundRouter(s, &stubAuthZ{}, wf)
	g := createBound(t, r)
	_, _, g = requestApproval(r, g, "delegator-1", approverA)
	wf.getErr = fmt.Errorf("%w: connection refused", domain.ErrWorkflowUnavailable)
	if code, pc, _ := activate(r, g, "delegator-1"); code != http.StatusServiceUnavailable || pc != "approval_service_unavailable" {
		t.Fatalf("workflow-svc down at activation: %d %s", code, pc)
	}
	if code, pc, _ := requestApproval(r, g, "delegator-1", "approver-b"); code != http.StatusServiceUnavailable || pc != "approval_service_unavailable" {
		t.Fatalf("workflow-svc down at a second request: %d %s", code, pc)
	}
}

// The approval covered the window it was asked for: a longer one is a new
// delegation, approved again.
func TestApproval_BoundGrantIsNotExtended(t *testing.T) {
	s := newStubStore()
	wf := newStubWorkflow()
	r := newBoundRouter(s, &stubAuthZ{}, wf)
	g := createBound(t, r)
	_, _, g = requestApproval(r, g, "delegator-1", approverA)
	a := wf.answers[*g.ApprovalWorkflowID]
	a.Status, a.Deciders = "APPROVED", []string{approverA}
	_, _, g = activate(r, g, "delegator-1")
	rr := doReq(r, http.MethodPost, fmt.Sprintf("/v1/delegations/%s/extend?expected_version=%d", g.DelegationID, g.Version),
		map[string]any{"new_effective_to": g.EffectiveTo.Add(72 * time.Hour), "correlation_id": uuid.NewString(), "reason": "longer"}, "delegator-1", "")
	var p struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(rr.Body).Decode(&p)
	if rr.Code != http.StatusConflict || p.Code != "workflow_approval_required" {
		t.Fatalf("extend a bound grant: %d %s", rr.Code, p.Code)
	}
	if s.refusals[len(s.refusals)-1] != "workflow_approval_required" {
		t.Fatalf("refusal not recorded: %v", s.refusals)
	}
}
