package handler_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/payroll-exceptions-svc/internal/domain"
)

func raiseOne(t *testing.T, r chi.Router, extra map[string]any) (int, domain.PayrollException) {
	t.Helper()
	body := map[string]any{
		"payroll_run_id": "prun-1", "exception_code": "X", "severity": "BLOCKER",
		"description": "d", "correlation_id": "corr-" + t.Name(),
	}
	for k, v := range extra {
		body[k] = v
	}
	rr := doReq(r, http.MethodPost, "/v1/payroll-exceptions", body, "p1")
	var e domain.PayrollException
	_ = json.Unmarshal(rr.Body.Bytes(), &e)
	return rr.Code, e
}

func TestRaise_AcceptsAssigneeAndDeadline(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubEmployeeValidator{})
	code, e := raiseOne(t, r, map[string]any{"assignee": " payroll-lead ", "due_at": "2026-12-10"})
	if code != http.StatusCreated {
		t.Fatalf("code %d", code)
	}
	if e.Assignee == nil || *e.Assignee != "payroll-lead" {
		t.Errorf("assignee not trimmed/kept: %v", e.Assignee)
	}
	if e.DueAt == nil || e.DueAt.Format("2006-01-02") != "2026-12-10" {
		t.Errorf("due_at: %v", e.DueAt)
	}
}

func TestRaise_WithoutTriageLeavesThemNil(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubEmployeeValidator{})
	_, e := raiseOne(t, r, nil)
	if e.Assignee != nil || e.DueAt != nil || e.EvidenceRef != nil {
		t.Errorf("absent triage must stay nil: %+v", e)
	}
}

func TestRaise_RejectsBadDeadline(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubEmployeeValidator{})
	if code, _ := raiseOne(t, r, map[string]any{"due_at": "next friday"}); code != http.StatusBadRequest {
		t.Errorf("bad deadline: %d", code)
	}
	if code, _ := raiseOne(t, r, map[string]any{"assignee": strings.Repeat("a", 256)}); code != http.StatusBadRequest {
		t.Errorf("long assignee: %d", code)
	}
}

func TestAssign_MovesToInReviewAndRejectsClosed(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubEmployeeValidator{})
	_, e := raiseOne(t, r, nil)

	rr := doReq(r, http.MethodPost, "/v1/payroll-exceptions/"+e.ExceptionID+"/assign",
		map[string]any{"assignee": "alice", "due_at": "2026-12-15T10:00:00Z"}, "p1")
	if rr.Code != http.StatusOK {
		t.Fatalf("assign: %d %s", rr.Code, rr.Body.String())
	}
	var got domain.PayrollException
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if got.Status != "IN_REVIEW" || got.Assignee == nil || *got.Assignee != "alice" {
		t.Errorf("assign result: %+v", got)
	}

	// A blank assignee is refused.
	if rr := doReq(r, http.MethodPost, "/v1/payroll-exceptions/"+e.ExceptionID+"/assign",
		map[string]any{"assignee": " "}, "p1"); rr.Code != http.StatusBadRequest {
		t.Errorf("blank assignee: %d", rr.Code)
	}

	// Once resolved, it cannot be reassigned.
	if rr := doReq(r, http.MethodPost, "/v1/payroll-exceptions/"+e.ExceptionID+"/resolve",
		map[string]any{"resolution_notes": "ok", "evidence_ref": "TICKET-9"}, "p1"); rr.Code != http.StatusOK {
		t.Fatalf("resolve: %d %s", rr.Code, rr.Body.String())
	} else {
		var res domain.PayrollException
		_ = json.Unmarshal(rr.Body.Bytes(), &res)
		if res.EvidenceRef == nil || *res.EvidenceRef != "TICKET-9" {
			t.Errorf("evidence_ref not returned: %+v", res.EvidenceRef)
		}
	}
	if rr := doReq(r, http.MethodPost, "/v1/payroll-exceptions/"+e.ExceptionID+"/assign",
		map[string]any{"assignee": "bob"}, "p1"); rr.Code != http.StatusConflict {
		t.Errorf("reassign closed: %d", rr.Code)
	}
}

func TestAssign_RequiresPrincipalAndPermission(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubEmployeeValidator{})
	_, e := raiseOne(t, r, nil)
	if rr := doReq(r, http.MethodPost, "/v1/payroll-exceptions/"+e.ExceptionID+"/assign",
		map[string]any{"assignee": "a"}, ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("no principal: %d", rr.Code)
	}
	denied := newRouter(s, &stubPublisher{}, &stubAuthZ{err: domain.ErrAuthorizationDenied}, &stubEmployeeValidator{})
	if rr := doReq(denied, http.MethodPost, "/v1/payroll-exceptions/"+e.ExceptionID+"/assign",
		map[string]any{"assignee": "a"}, "p1"); rr.Code != http.StatusForbidden {
		t.Errorf("denied: %d", rr.Code)
	}
}
