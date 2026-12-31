package handler_test

// Handler regressions for the decisions taken after the 28 Dec 2026 live test:
// a case status change needs CASE_MANAGE on the case's own legal entity (it
// needed only WORKFLOW_READ at the platform scope); a work-item escalation
// moves the item and needs a reason (it only emitted an event); GET /v1/cases
// answers {records, next_cursor} with keyset paging (it was a bare array).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/workflow-svc/internal/domain"
)

const caseEntity = "22222222-2222-2222-2222-222222222222"

func caseForTransition() *domain.Case {
	return &domain.Case{CaseID: "55555555-5555-4555-8555-555555555555", TenantID: testTenant, LegalEntityID: caseEntity,
		CaseState: "TRIAGED", CreatedByPrincipalID: "opener-1", RowVersion: 2}
}

func TestCase_TransitionNeedsCaseManageOnTheCaseEntity(t *testing.T) {
	c := caseForTransition()
	path := "/v1/cases/" + c.CaseID + "/status"

	a := &stubAuthz{}
	s := &stubStore{caseCreated: c, caseTransitioned: c}
	if w := post(newTestRouterFull(s, &stubPublisher{}, a), path, "admin-1", `{"case_state":"IN_PROGRESS"}`, nil); w.Code != http.StatusOK {
		t.Fatalf("granted: want 200, got %d: %s", w.Code, w.Body.String())
	}
	if len(a.asked) != 1 || a.asked[0] != "CASE_MANAGE" || a.entities[0] != caseEntity || a.owners[0] != "opener-1" {
		t.Fatalf("want one CASE_MANAGE check on %s owned by opener-1, got asked=%v entities=%v owners=%v", caseEntity, a.asked, a.entities, a.owners)
	}

	denied := &stubAuthz{err: domain.ErrAuthorizationDenied}
	s = &stubStore{caseCreated: c, caseTransitioned: c}
	w := post(newTestRouterFull(s, &stubPublisher{}, denied), path, "reader-1", `{"case_state":"CLOSED","reason":"done"}`, nil)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "CASE_MANAGE") {
		t.Fatalf("denied: want 403 naming CASE_MANAGE, got %d: %s", w.Code, w.Body.String())
	}
	if s.caseTransition.CaseID != "" {
		t.Fatalf("a refused change must not reach the store")
	}

	down := &stubAuthz{err: domain.ErrAuthorizationServiceUnavailable}
	if w := post(newTestRouterFull(&stubStore{caseCreated: c, caseTransitioned: c}, &stubPublisher{}, down), path, "admin-1", `{"case_state":"IN_PROGRESS"}`, nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("authz down: want 503 (fail closed), got %d", w.Code)
	}

	a = &stubAuthz{}
	if w := post(newTestRouterFull(&stubStore{caseFindErr: domain.ErrCaseNotFound}, &stubPublisher{}, a), path, "admin-1", `{"case_state":"IN_PROGRESS"}`, nil); w.Code != http.StatusNotFound || len(a.asked) != 0 {
		t.Fatalf("unknown case: want 404 before any authz check, got %d asked=%v", w.Code, a.asked)
	}
}

func TestWorkItem_EscalateNeedsAReasonAndADestination(t *testing.T) {
	item := &domain.WorkItem{WorkItemID: "44444444-4444-4444-8444-444444444444", TenantID: testTenant, State: "CLAIMED", RowVersion: 4}
	path := "/v1/work-items/" + item.WorkItemID + "/escalate"
	for name, body := range map[string]string{
		"no body":        ``,
		"no reason":      `{"queue":"tier-2"}`,
		"blank reason":   `{"reason":"  ","queue":"tier-2"}`,
		"no destination": `{"reason":"stuck for a week"}`,
		"blank values":   `{"reason":"stuck","queue":" ","new_assignee_principal_id":""}`,
	} {
		s := &stubStore{workItem: item}
		w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "lead-1", body, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d: %s", name, w.Code, w.Body.String())
		}
		if s.lastEscalate.WorkItemID != "" {
			t.Fatalf("%s: a refused escalation must not reach the store", name)
		}
	}

	s := &stubStore{workItem: item}
	w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "lead-1",
		`{"reason":" stuck for a week ","queue":" tier-2 ","new_assignee_principal_id":"senior-1"}`, map[string]string{"If-Match": `"v4"`})
	if w.Code != http.StatusOK {
		t.Fatalf("valid escalation: want 200, got %d: %s", w.Code, w.Body.String())
	}
	p := s.lastEscalate
	if p.WorkItemID != item.WorkItemID || p.ExpectedVersion != 4 || p.Reason != "stuck for a week" || p.ActorPrincipalID != "lead-1" ||
		p.Queue == nil || *p.Queue != "tier-2" || p.NewAssignee == nil || *p.NewAssignee != "senior-1" {
		t.Fatalf("store got the wrong escalation: %+v", p)
	}

	s = &stubStore{workItem: item}
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "lead-1", `{"reason":"needs a specialist","queue":"tier-2"}`, nil); w.Code != http.StatusOK || s.lastEscalate.NewAssignee != nil {
		t.Fatalf("queue-only escalation: want 200 with no assignee, got %d %+v", w.Code, s.lastEscalate)
	}

	s = &stubStore{workItem: item, workItemErr: domain.ErrInvalidWorkItemTransition}
	if w := post(newTestRouterFull(s, &stubPublisher{}, &stubAuthz{}), path, "lead-1", `{"reason":"x","queue":"tier-2"}`, nil); w.Code != http.StatusConflict {
		t.Fatalf("terminal item: want 409, got %d", w.Code)
	}
}

func TestListCases_AnswersRecordsAndPagesByCursor(t *testing.T) {
	base := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	var all []*domain.Case
	for i := 0; i < 3; i++ {
		all = append(all, &domain.Case{CaseID: "5555555" + string(rune('0'+i)) + "-5555-4555-8555-555555555555",
			TenantID: testTenant, CreatedAt: base.Add(-time.Duration(i) * time.Minute)})
	}

	// limit=2 and the store answers limit+1 rows: a next page follows.
	s := &stubStore{caseList: all}
	w := listCases(t, s, "?limit=2")
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	if s.lastCaseFilter.Limit != 3 {
		t.Fatalf("the store must be asked for one row more than the page, got limit %d", s.lastCaseFilter.Limit)
	}
	var page struct {
		Records    []domain.Case `json:"records"`
		NextCursor string        `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("body is not {records, next_cursor}: %v: %s", err, w.Body.String())
	}
	if len(page.Records) != 2 || page.NextCursor == "" {
		t.Fatalf("want 2 records and a cursor, got %d records cursor %q", len(page.Records), page.NextCursor)
	}

	// The cursor names the last record of the page.
	s = &stubStore{caseList: all[2:]}
	if w := listCases(t, s, "?limit=2&cursor="+page.NextCursor); w.Code != http.StatusOK {
		t.Fatalf("page 2: want 200, got %d: %s", w.Code, w.Body.String())
	}
	f := s.lastCaseFilter
	if f.AfterID != all[1].CaseID || f.AfterCreatedAt == nil || !f.AfterCreatedAt.Equal(all[1].CreatedAt) {
		t.Fatalf("page 2 must start after %s @ %s, got %q @ %v", all[1].CaseID, all[1].CreatedAt, f.AfterID, f.AfterCreatedAt)
	}

	// Last page: no cursor; an empty list is records: [].
	s = &stubStore{}
	w = listCases(t, s, "")
	if !strings.Contains(w.Body.String(), `"records":[]`) || strings.Contains(w.Body.String(), "next_cursor") {
		t.Fatalf("empty list: want records [] and no cursor, got %s", w.Body.String())
	}

	if w := listCases(t, &stubStore{}, "?cursor=not-a-cursor"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_cursor") {
		t.Fatalf("bad cursor: want 400 invalid_cursor, got %d: %s", w.Code, w.Body.String())
	}
}
