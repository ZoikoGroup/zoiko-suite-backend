package handler_test

// Tracker ID-15: correlation_id is the idempotency key of CreateJournal and CopyJournal. A repeat is answered with the first
// journal only when it is the same request; the same correlation_id with another request is 409, never the first journal
// reported as the caller's.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/general-ledger-svc/internal/domain"
)

func createdJournal(t *testing.T, rec *httptest.ResponseRecorder, want int) domain.JournalWithLines {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("expected %d, got %d: %s", want, rec.Code, rec.Body.String())
	}
	var j domain.JournalWithLines
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	return j
}

func wantKeyConflict(t *testing.T, rec *httptest.ResponseRecorder, what string) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Fatalf("%s: expected 409, got %d: %s", what, rec.Code, rec.Body.String())
	}
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Error != "idempotency_key_conflict" {
		t.Fatalf("%s: expected idempotency_key_conflict, got %s", what, rec.Body.String())
	}
}

func TestCreateJournal_ARetryReplaysAndSaysSo(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	first := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1"), http.StatusCreated)
	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if again := createdJournal(t, rec, http.StatusOK); again.JournalID != first.JournalID {
		t.Fatalf("a retry returns the first journal: %s, want %s", again.JournalID, first.JournalID)
	}
	if rec.Header().Get("Idempotent-Replay") != "true" {
		t.Fatal("a replay says so")
	}
	if len(s.journals) != 1 {
		t.Fatalf("one journal, got %d", len(s.journals))
	}
}

func TestCreateJournal_TheSameCorrelationForAnotherRequestIsRefused(t *testing.T) {
	for name, change := range map[string]func(*domain.CreateJournalRequest){
		"another amount": func(q *domain.CreateJournalRequest) {
			q.Lines[0].DebitAmount, q.Lines[1].CreditAmount = domain.MustAmount("200"), domain.MustAmount("200")
		},
		"another account":     func(q *domain.CreateJournalRequest) { q.Lines[0].AccountCode = "1100" },
		"another description": func(q *domain.CreateJournalRequest) { q.Description = "another journal" },
		"another period":      func(q *domain.CreateJournalRequest) { q.FiscalPeriod = "2026-08" },
		"another entity":      func(q *domain.CreateJournalRequest) { q.LegalEntityID = "e2" },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
			first := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1"), http.StatusCreated)
			q := validCreateReq()
			change(&q)
			wantKeyConflict(t, doRequest(r, http.MethodPost, "/v1/journals/", q, "principal-1"), name)
			if len(s.journals) != 1 || s.journals[first.JournalID].Description != "test journal" {
				t.Fatal("a refusal writes nothing and leaves the first journal as it was")
			}
		})
	}
}

// The book and the evidence can come from the envelope instead of the body; a repeat that would have filed the journal in
// another book is another request.
func TestCreateJournal_AnotherBookOnTheEnvelopeIsAnotherRequest(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createdJournal(t, doRequestWithHeaders(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1", map[string]string{"X-Book-Id": "IFRS"}), http.StatusCreated)
	createdJournal(t, doRequestWithHeaders(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1", map[string]string{"X-Book-Id": "IFRS"}), http.StatusOK)
	wantKeyConflict(t, doRequestWithHeaders(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1", map[string]string{"X-Book-Id": "LOCAL_GAAP"}), "another book")
}

// The look-up comes before the period, account and control checks: a retry gets its journal even after the period closed.
func TestCreateJournal_ARetryAfterThePeriodClosedStillReplays(t *testing.T) {
	s := newStubStore()
	c := &stubClose{}
	r := newRouterWithClose(s, &stubPublisher{}, &stubAuthZ{}, c)
	first := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1"), http.StatusCreated)
	c.err = domain.ErrPeriodLocked
	if again := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1"), http.StatusOK); again.JournalID != first.JournalID {
		t.Fatal("the retry returns its journal")
	}
	q := validCreateReq()
	q.CorrelationID = "corr-new"
	if rec := doRequest(r, http.MethodPost, "/v1/journals/", q, "principal-1"); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("a new journal in the closed period is still refused: %d", rec.Code)
	}
}

// Two requests with the same correlation_id race: the loser's insert finds the winner's journal, and the store refuses it
// when it was another request.
func TestCreateJournal_ALostRaceWithAnotherRequestIs409(t *testing.T) {
	s := newStubStore()
	s.createErr = domain.ErrIdempotencyKeyConflict
	wantKeyConflict(t, doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1"), "lost race")
}

func TestCopyJournal_ARetryReplaysAndAnotherCopyIsRefused(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	src := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1"), http.StatusCreated)
	copyPath := "/v1/journals/" + src.JournalID + "/copy"
	body := map[string]any{"correlation_id": "copy-1", "description": "copied"}
	cp := createdJournal(t, doRequest(r, http.MethodPost, copyPath, body, "principal-1"), http.StatusCreated)

	// the source is a draft and may be amended; the copy's retry is the same request all the same
	s.lines[src.JournalID][0].DebitAmount, s.lines[src.JournalID][1].CreditAmount = domain.MustAmount("300"), domain.MustAmount("300")
	if again := createdJournal(t, doRequest(r, http.MethodPost, copyPath, body, "principal-1"), http.StatusOK); again.JournalID != cp.JournalID {
		t.Fatal("a retried copy returns the first copy")
	}
	wantKeyConflict(t, doRequest(r, http.MethodPost, copyPath, map[string]any{"correlation_id": "copy-1", "description": "other"}, "principal-1"), "another copy body")

	other := validCreateReq()
	other.CorrelationID = "corr-2"
	src2 := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/", other, "principal-1"), http.StatusCreated)
	wantKeyConflict(t, doRequest(r, http.MethodPost, "/v1/journals/"+src2.JournalID+"/copy", body, "principal-1"), "a copy of another journal")

	// a create and a copy are different commands even when the create's body happens to match
	q := validCreateReq()
	q.CorrelationID = "copy-1"
	wantKeyConflict(t, doRequest(r, http.MethodPost, "/v1/journals/", q, "principal-1"), "a create reusing a copy's correlation_id")
	if len(s.journals) != 3 {
		t.Fatalf("two sources and one copy, got %d journals", len(s.journals))
	}
}

// A journal without a recorded hash predates migration 000042 or came from another path. A plain create is replayed as it
// always was; a reversal, correction, recurring instance or posting is never a create request's journal.
func TestCreateJournal_AJournalWithoutAHash(t *testing.T) {
	id := "11111111-1111-1111-1111-111111111111"
	for name, c := range map[string]struct {
		shape  func(*domain.JournalHeader)
		replay bool
	}{
		"a plain create from before the migration": {func(*domain.JournalHeader) {}, true},
		"a reversal":          {func(h *domain.JournalHeader) { h.ReversalOfJournalID = &id }, false},
		"a correction":        {func(h *domain.JournalHeader) { h.CorrectionOfJournalID = &id }, false},
		"a recurring run":     {func(h *domain.JournalHeader) { h.RecurringTemplateID = &id }, false},
		"an event posting":    {func(h *domain.JournalHeader) { h.SourceEventID = &id }, false},
		"a kernel posting":    {func(h *domain.JournalHeader) { h.PostingExecutionID = &id }, false},
		"an accounting event": {func(h *domain.JournalHeader) { h.SourceAccountingEventID = &id }, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			h := &domain.JournalHeader{JournalID: "legacy-1", TenantID: testTenantID, LegalEntityID: "e1", CorrelationID: "corr-1", Status: domain.JournalStatusPending}
			c.shape(h)
			s.journals[h.JournalID], s.byCorrelation["corr-1"] = h, h.JournalID
			rec := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
			if c.replay {
				if j := createdJournal(t, rec, http.StatusOK); j.JournalID != "legacy-1" {
					t.Fatal("replayed")
				}
				return
			}
			wantKeyConflict(t, rec, name)
		})
	}
}

// The overrides only decide whether a journal is admitted now, and a caller derives them from the period's state when it sends
// (financial-close-svc sets the soft-close override in SOFT_CLOSE, not in CLOSE_REVIEW). A retry across a period transition is
// still the same request.
func TestCreateJournal_ARetryWithOtherAdmissionOverridesStillReplays(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	q := validCreateReq()
	q.OverrideSoftClose, q.SoftCloseOverrideReason = true, "designated close journal"
	first := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/", q, "principal-1"), http.StatusCreated)
	retry := validCreateReq()
	retry.OverrideControlAccountRestriction = true
	if again := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/", retry, "principal-1"), http.StatusOK); again.JournalID != first.JournalID {
		t.Fatal("the retry replays")
	}

	src := first.JournalID
	body := map[string]any{"correlation_id": "copy-o", "override_soft_close": true, "soft_close_override_reason": "soft close"}
	cp := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/"+src+"/copy", body, "principal-1"), http.StatusCreated)
	if again := createdJournal(t, doRequest(r, http.MethodPost, "/v1/journals/"+src+"/copy", map[string]any{"correlation_id": "copy-o"}, "principal-1"), http.StatusOK); again.JournalID != cp.JournalID {
		t.Fatal("the copy's retry replays")
	}
}
