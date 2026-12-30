package handler_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/handler"
	"zoiko.io/general-ledger-svc/internal/workload"
)

// Tracker TR-05d4b (CTO directive ZS-FIN-CTO-003 Q12): what treasury-svc may do with its own identity, once the
// workload port (internal/workload, tested there over real mutual TLS) has admitted it. Here the port's outcome is
// put in the request context directly, as workload.Scope does.

const (
	treasuryPrincipal = "sa-treasury-t1"
	treasuryActor     = "person-who-pressed-correct"
	transferSource    = "transfer-0001"
)

// asTreasury sends a request as treasury-svc's workload identity in the test tenant: the identity headers the gate
// stamps from the envelope, and the caller workload.Scope puts in the context.
func asTreasury(r chi.Router, method, path string, body any) *httptest.ResponseRecorder {
	return asWorkload(r, method, path, body, workload.Caller{Workload: "treasury-svc", PrincipalID: treasuryPrincipal, TenantID: testTenantID})
}

func asWorkload(r chi.Router, method, path string, body any, c workload.Caller) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", c.PrincipalID)
	req.Header.Set("X-Tenant-Id", c.TenantID)
	req = req.WithContext(workload.WithCaller(req.Context(), c))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// eventPosted makes journal j the journal an accounting event posted: its source event's execution is an EVENT
// execution that wrote it, as the transfer's own posting would be.
func eventPosted(s *stubStore, j, source, kind string) {
	s.journals[j].SourceEventID = &source
	id := uuid.NewString()
	s.postingExecutions[id] = &domain.PostingExecution{ExecutionID: id, TenantID: testTenantID, LegalEntityID: "e1", Kind: kind,
		SourceEventID: &source, Status: domain.PostingExecutionStatusCommitted, JournalID: &j}
	s.bySourceEvent[testTenantID+"|"+source] = id
}

// treasuryReturn is the directive's example return, sent by treasury on behalf of the person who pressed "correct".
func treasuryReturn(j, rec, cash, source string) domain.PostAccountingEventRequest {
	q := tr05dReturn(j, rec, cash, source)
	q.Correction.AccountableActorID = treasuryActor
	return q
}

func TestTR05d4b_TreasuryCorrectsAnEventPostedJournalAsItself(t *testing.T) {
	s := newStubStore()
	a := &stubAuthZ{}
	r := newRouter(s, &stubPublisher{}, a)
	j, rec, cash := tr05dOriginal(s)
	eventPosted(s, j, transferSource, domain.PostingExecutionKindEvent)

	// What treasury reads before it corrects: the transfer's execution and its journal.
	if res := asTreasury(r, http.MethodGet, "/v1/postings/by-source?source_event_id="+transferSource, nil); res.Code != http.StatusOK {
		t.Fatalf("by-source: %d %s", res.Code, res.Body.String())
	}
	if res := asTreasury(r, http.MethodGet, "/v1/journals/"+j, nil); res.Code != http.StatusOK {
		t.Fatalf("journal: %d %s", res.Code, res.Body.String())
	}

	res := asTreasury(r, http.MethodPost, "/v1/postings/events", treasuryReturn(j, rec, cash, "treasury-return:r-1"))
	if res.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", res.Code, res.Body.String())
	}
	if len(s.corrections) != 1 {
		t.Fatalf("corrections: %d", len(s.corrections))
	}
	c := s.corrections[0]
	if c.CreatedByPrincipalID != treasuryPrincipal || c.CreatedByWorkload != "treasury-svc" || c.AccountableActorID != treasuryActor {
		t.Fatalf("the workload and the accountable person are recorded apart: %+v", c)
	}
	for _, act := range a.actions {
		if act == "GL_POSTING_EXECUTE" || act == "GL_POSTING_VIEW" {
			t.Fatalf("a workload is checked under its own narrow action, never the general one: %v", a.actions)
		}
	}
	if !slices.Contains(a.actions, "GL_TREASURY_RETURN_CORRECT") {
		t.Fatalf("actions checked: %v", a.actions)
	}

	// Treasury reads back its own correction's execution (what its recovery queue does after a timeout).
	if res := asTreasury(r, http.MethodGet, "/v1/postings/by-source?source_event_id=treasury-return:r-1", nil); res.Code != http.StatusOK {
		t.Fatalf("own correction by-source: %d %s", res.Code, res.Body.String())
	}
	// The same correction again is the earlier result.
	if again := asTreasury(r, http.MethodPost, "/v1/postings/events", treasuryReturn(j, rec, cash, "treasury-return:r-1")); again.Code != http.StatusOK || len(s.corrections) != 1 {
		t.Fatalf("replay: %d %s", again.Code, again.Body.String())
	}
}

func TestTR05d4b_EverythingElseATreasuryRequestAsksIsRefused(t *testing.T) {
	type tc struct {
		name   string
		setup  func(*stubStore, *stubAuthZ, string)
		mutate func(*domain.PostAccountingEventRequest)
		code   int
		errKey string
	}
	none := func(*stubStore, *stubAuthZ, string) {}
	keep := func(*domain.PostAccountingEventRequest) {}
	for _, c := range []tc{
		{"an ordinary event, not a correction", none, func(q *domain.PostAccountingEventRequest) {
			ord := validPostEventReq()
			ord.SourceEventID = "treasury-return:ordinary"
			*q = ord
		}, 403, "workload_scope"},
		{"a source outside its namespace", none, func(q *domain.PostAccountingEventRequest) { q.SourceEventID = "transfer-0002" }, 403, "workload_source"},
		{"another workload's look-alike", none, func(q *domain.PostAccountingEventRequest) { q.SourceEventID = "xtreasury-return:r" }, 403, "workload_source"},
		{"the bare prefix", none, func(q *domain.PostAccountingEventRequest) { q.SourceEventID = "treasury-return:" }, 403, "workload_source"},
		{"a soft-close override", none, func(q *domain.PostAccountingEventRequest) {
			q.OverrideSoftClose, q.SoftCloseOverrideReason = true, "late return"
		}, 403, "workload_scope"},
		{"no accountable person", none, func(q *domain.PostAccountingEventRequest) { q.Correction.AccountableActorID = "" }, 400, "invalid_accountable_actor"},
		{"the workload named as the person", none, func(q *domain.PostAccountingEventRequest) {
			q.Correction.AccountableActorID = treasuryPrincipal
		}, 400, "invalid_accountable_actor"},
		{"a padded person", none, func(q *domain.PostAccountingEventRequest) { q.Correction.AccountableActorID = " " + treasuryActor }, 400, "invalid_accountable_actor"},
		{"a person id over 255 characters", none, func(q *domain.PostAccountingEventRequest) {
			q.Correction.AccountableActorID = strings.Repeat("p", 256)
		}, 400, "invalid_accountable_actor"},
		{"no grant on the entity", func(_ *stubStore, a *stubAuthZ, _ string) {
			a.err, a.denyAction = domain.ErrAuthorizationDenied, "GL_TREASURY_RETURN_CORRECT"
		}, keep, 403, ""},
		{"a manual journal", func(s *stubStore, _ *stubAuthZ, j string) { s.journals[j].SourceEventID = nil }, keep, 403, "workload_scope"},
		{"a manual journal carrying a source id", func(s *stubStore, _ *stubAuthZ, j string) {
			other := "manual-ref-1"
			s.journals[j].SourceEventID = &other
		}, keep, 403, "workload_scope"},
		{"a journal an approved manual journal wrote", func(s *stubStore, _ *stubAuthZ, j string) {
			s.postingExecutions[s.bySourceEvent[testTenantID+"|"+transferSource]].Kind = domain.PostingExecutionKindApprovedJournal
		}, keep, 403, "workload_scope"},
		{"a source whose execution wrote another journal", func(s *stubStore, _ *stubAuthZ, j string) {
			other := uuid.NewString()
			s.postingExecutions[s.bySourceEvent[testTenantID+"|"+transferSource]].JournalID = &other
		}, keep, 403, "workload_scope"},
		{"another tenant's journal", func(s *stubStore, _ *stubAuthZ, j string) { s.journals[j].TenantID = "t2" }, keep, 404, "journal_not_found"},
		{"the journal cannot be read", func(s *stubStore, _ *stubAuthZ, _ string) { s.getErr = errors.New("connection reset") }, keep, 503, "store_unavailable"},
		{"the journal's execution cannot be read", func(s *stubStore, _ *stubAuthZ, _ string) {
			// Only the original's execution: the correction's own duplicate check would answer 503 by itself.
			s.bySourceErr, s.bySourceErrFor = errors.New("connection reset"), transferSource
		}, keep, 503, "store_unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStore()
			a := &stubAuthZ{}
			j, rec, cash := tr05dOriginal(s)
			eventPosted(s, j, transferSource, domain.PostingExecutionKindEvent)
			c.setup(s, a, j)
			executions := len(s.postingExecutions)
			q := treasuryReturn(j, rec, cash, "treasury-return:r-1")
			c.mutate(&q)
			res := asTreasury(newRouter(s, &stubPublisher{}, a), http.MethodPost, "/v1/postings/events", q)
			if res.Code != c.code || !strings.Contains(res.Body.String(), c.errKey) {
				t.Fatalf("expected %d %s, got %d %s", c.code, c.errKey, res.Code, res.Body.String())
			}
			if len(s.corrections) != 0 || len(s.postingExecutions) != executions {
				t.Fatal("a refused request records nothing")
			}
		})
	}
}

func TestTR05d4b_TreasuryReadsOnlyWhatAnEventPosted(t *testing.T) {
	s := newStubStore()
	a := &stubAuthZ{}
	r := newRouter(s, &stubPublisher{}, a)
	j, _, _ := tr05dOriginal(s)
	manual, _, _ := tr05dOriginal(s)
	other, _, _ := tr05dOriginal(s)
	eventPosted(s, j, transferSource, domain.PostingExecutionKindEvent)
	eventPosted(s, other, "transfer-other-tenant", domain.PostingExecutionKindEvent)
	s.journals[other].TenantID = "t2"
	approved := uuid.NewString()
	s.postingExecutions[approved] = &domain.PostingExecution{ExecutionID: approved, TenantID: testTenantID, LegalEntityID: "e1",
		Kind: domain.PostingExecutionKindApprovedJournal, Status: domain.PostingExecutionStatusCommitted, JournalID: &manual}
	s.bySourceEvent[testTenantID+"|manual-approval-1"] = approved

	for _, c := range []struct {
		name, path string
		code       int
		errKey     string
	}{
		{"an event's journal", "/v1/journals/" + j, 200, ""},
		{"a manual journal", "/v1/journals/" + manual, 403, "workload_scope"},
		{"another tenant's journal", "/v1/journals/" + other, 404, "journal_not_found"},
		{"an event's execution", "/v1/postings/by-source?source_event_id=" + transferSource, 200, ""},
		{"an approved manual journal's execution", "/v1/postings/by-source?source_event_id=manual-approval-1", 403, "workload_scope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := asTreasury(r, http.MethodGet, c.path, nil)
			if res.Code != c.code || !strings.Contains(res.Body.String(), c.errKey) {
				t.Fatalf("expected %d %s, got %d %s", c.code, c.errKey, res.Code, res.Body.String())
			}
		})
	}

	// Each read is authorized under the workload's action on the entity. The transfer's execution is also read under
	// TR-05b1's GL_TREASURY_TRANSFER_POST, so it is refused only without either (TestTR05b1_ReadingTheTransfersExecution).
	a.err, a.denyAction = domain.ErrAuthorizationDenied, "GL_TREASURY_RETURN_CORRECT"
	if res := asTreasury(r, http.MethodGet, "/v1/journals/"+j, nil); res.Code != http.StatusForbidden {
		t.Fatalf("journal without the grant: %d %s", res.Code, res.Body.String())
	}
	a.denyAction = ""
	if res := asTreasury(r, http.MethodGet, "/v1/postings/by-source?source_event_id="+transferSource, nil); res.Code != http.StatusForbidden {
		t.Fatalf("execution without either grant: %d %s", res.Code, res.Body.String())
	}
	a.denyAction = "GL_TREASURY_RETURN_CORRECT"
	// A person's reads are unchanged.
	if res := doRequest(r, http.MethodGet, "/v1/journals/"+manual, nil, "auditor"); res.Code != http.StatusOK {
		t.Fatalf("a person reads a manual journal: %d", res.Code)
	}
	a.err, a.denyAction = nil, ""
	if res := doRequest(r, http.MethodGet, "/v1/postings/by-source?source_event_id=manual-approval-1", nil, "auditor"); res.Code != http.StatusOK {
		t.Fatalf("a person reads an approved journal's execution: %d", res.Code)
	}
}

func TestTR05d4b_APersonIsTheirOwnAccountableActor(t *testing.T) {
	s := newStubStore()
	a := &stubAuthZ{}
	r := newRouter(s, &stubPublisher{}, a)
	j, rec, cash := tr05dOriginal(s)

	someoneElse := tr05dReturn(j, rec, cash, "treasury-return:p-1")
	someoneElse.Correction.AccountableActorID = "another-person"
	if res := doRequest(r, http.MethodPost, "/v1/postings/events", someoneElse, "controller-1"); res.Code != http.StatusBadRequest ||
		!strings.Contains(res.Body.String(), "invalid_accountable_actor") {
		t.Fatalf("a person naming someone else: %d %s", res.Code, res.Body.String())
	}
	self := tr05dReturn(j, rec, cash, "treasury-return:p-2")
	self.Correction.AccountableActorID = "controller-1"
	if res := doRequest(r, http.MethodPost, "/v1/postings/events", self, "controller-1"); res.Code != http.StatusCreated {
		t.Fatalf("a person naming themself: %d %s", res.Code, res.Body.String())
	}
	if res := doRequest(r, http.MethodPost, "/v1/postings/events", tr05dReturn(j, rec, cash, "treasury-return:p-3"), "controller-2"); res.Code != http.StatusCreated {
		t.Fatalf("a person naming nobody: %d %s", res.Code, res.Body.String())
	}
	if len(s.corrections) != 2 {
		t.Fatalf("corrections: %d", len(s.corrections))
	}
	for i, want := range []string{"controller-1", "controller-2"} {
		if c := s.corrections[i]; c.AccountableActorID != want || c.CreatedByPrincipalID != want || c.CreatedByWorkload != "" {
			t.Fatalf("correction %d: %+v", i, c)
		}
	}
	if !slices.Contains(a.actions, "GL_POSTING_EXECUTE") || slices.Contains(a.actions, "GL_TREASURY_RETURN_CORRECT") {
		t.Fatalf("a person is checked as before: %v", a.actions)
	}
}

// A workload's correction whose posting transaction failed is reprocessed by a person: the person it named stays
// accountable, the person reprocessing is the creator, and no workload is recorded as having written it.
func TestTR05d4b_AReprocessKeepsThePersonTheWorkloadNamed(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	j, rec, cash := tr05dOriginal(s)
	eventPosted(s, j, transferSource, domain.PostingExecutionKindEvent)
	s.correctionErr = errors.New("connection reset")
	if res := asTreasury(r, http.MethodPost, "/v1/postings/events", treasuryReturn(j, rec, cash, "treasury-return:r-7")); res.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d %s", res.Code, res.Body.String())
	}
	s.correctionErr = nil
	execID := s.bySourceEvent[testTenantID+"|treasury-return:r-7"]
	if rp := doRequest(r, http.MethodPost, "/v1/postings/"+execID+"/reprocess", nil, "ops-1"); rp.Code != http.StatusOK || len(s.corrections) != 1 {
		t.Fatalf("reprocess: %d %s", rp.Code, rp.Body.String())
	}
	if c := s.corrections[0]; c.AccountableActorID != treasuryActor || c.CreatedByPrincipalID != "ops-1" || c.CreatedByWorkload != "" {
		t.Fatalf("reprocessed correction: %+v", c)
	}
}

// The workload port admits treasury-svc to the three routes it calls and nothing else.
func TestTR05d4b_TreasuryRoutes(t *testing.T) {
	routes := handler.WorkloadRoutes()
	if len(routes) != 1 || len(routes["treasury-svc"]) != 3 {
		t.Fatalf("routes: %v", routes)
	}
	admits := func(method, path string) bool {
		for _, rt := range routes["treasury-svc"] {
			if rt.Method == method && rt.Path.MatchString(path) {
				return true
			}
		}
		return false
	}
	for _, ok := range [][2]string{{"GET", "/v1/journals/j-1"}, {"GET", "/v1/postings/by-source"}, {"POST", "/v1/postings/events"}} {
		if !admits(ok[0], ok[1]) {
			t.Fatalf("%s %s is treasury's", ok[0], ok[1])
		}
	}
	for _, no := range [][2]string{{"GET", "/v1/journals/j-1/corrections"}, {"GET", "/v1/journals"}, {"POST", "/v1/journals/j-1"},
		{"POST", "/v1/journals"}, {"POST", "/v1/postings/reversals"}, {"POST", "/v1/postings/e-1/reprocess"}, {"GET", "/v1/postings/events"},
		{"POST", "/v1/postings/events/x"}, {"GET", "/v1/journals/j-1/approve"}} {
		if admits(no[0], no[1]) {
			t.Fatalf("%s %s is not treasury's", no[0], no[1])
		}
	}
}
