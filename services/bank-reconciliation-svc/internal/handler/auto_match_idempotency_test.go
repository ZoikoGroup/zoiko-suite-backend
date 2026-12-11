package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/ledger"
)

// D7 (CTO directive): auto-match claims the whole batch with a stored summary and a deterministic operation id; each
// candidate is its own idempotent command, so a retried or resumed batch allocates nothing twice.

func autoMatchFixture() (*stubStore, *stubLedger) {
	s := newStubStore()
	for _, id := range []string{"l1", "l2"} {
		l := domain.StatementLine{StatementLineID: id, TenantID: "t1", LegalEntityID: "e1", Amount: exact.Must("1000"), Status: domain.StatementLineStatusUnmatched, GLCashAccountCode: cashAcct()}
		s.lines[id] = &l
		s.unmatchedInPopulation = append(s.unmatchedInPopulation, l)
	}
	pop := "pop-1"
	s.runPopulationID = &pop
	return s, &stubLedger{journal: finalizedJournal("e1", exact.Must("1000"))}
}

func postBatch(r http.Handler, key string, cands ...domain.AutoMatchCandidate) *httptest.ResponseRecorder {
	body, _ := json.Marshal(domain.RunAutomaticMatchingRequest{Candidates: cands})
	req := httptest.NewRequest(http.MethodPost, "/v1/reconciliation-runs/run-1/auto-match", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", testTenant)
	req.Header.Set("X-Principal-Id", "principal-1")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func decodeBatch(t *testing.T, rec *httptest.ResponseRecorder) domain.RunAutomaticMatchingResponse {
	t.Helper()
	var resp domain.RunAutomaticMatchingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return resp
}

func TestAutoMatch_RequiresAKey(t *testing.T) {
	s, l := autoMatchFixture()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, l)
	if rec := postBatch(r, "", domain.AutoMatchCandidate{StatementLineID: "l1", JournalID: "j1"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400 idempotency_key_required: %s", rec.Code, rec.Body.String())
	}
}

func TestAutoMatch_BatchIsRecordedAndReplayedWithoutReapplying(t *testing.T) {
	s, l := autoMatchFixture()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, l)
	cands := []domain.AutoMatchCandidate{{StatementLineID: "l1", JournalID: "j1"}, {StatementLineID: "l2", JournalID: "j2"}}

	first := postBatch(r, "batch-1", cands...)
	if first.Code != http.StatusOK {
		t.Fatalf("got %d: %s", first.Code, first.Body.String())
	}
	a := decodeBatch(t, first)
	if a.MatchedCount != 2 || a.OperationID == "" || a.Incomplete {
		t.Fatalf("unexpected summary: %+v", a)
	}
	if len(s.recorded) != 1 || s.recorded[0].Key != "batch-1" {
		t.Fatalf("the batch summary must be recorded once under the caller's key, got %+v", s.recorded)
	}
	calls := s.matchCalls

	again := postBatch(r, "batch-1", cands...)
	if again.Header().Get("Idempotent-Replayed") != "true" {
		t.Errorf("a retry must be answered from the stored summary")
	}
	if b := decodeBatch(t, again); b.OperationID != a.OperationID || b.MatchedCount != 2 {
		t.Errorf("the replayed summary must be the original: %+v", b)
	}
	if s.matchCalls != calls {
		t.Errorf("a replayed batch must not touch the store's match command again (%d -> %d)", calls, s.matchCalls)
	}

	// The same key with a different batch is a conflict, not a replay.
	if rec := postBatch(r, "batch-1", cands[0]); rec.Code != http.StatusConflict {
		t.Errorf("same key, different request: got %d, want 409", rec.Code)
	}
}

func TestAutoMatch_ResumedBatchReplaysWhatItAppliedAndFinishesTheRest(t *testing.T) {
	s, l := autoMatchFixture()
	// j2 cannot be verified yet: the ledger is down for it.
	l.byID = map[string]stubLedgerEntry{
		"j1": {journal: finalizedJournal("e1", exact.Must("1000"))},
		"j2": {err: ledger.ErrUnavailable},
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, l)
	cands := []domain.AutoMatchCandidate{{StatementLineID: "l1", JournalID: "j1"}, {StatementLineID: "l2", JournalID: "j2"}}

	first := decodeBatch(t, postBatch(r, "batch-2", cands...))
	if first.MatchedCount != 1 || !first.Incomplete || !first.Results[1].Retryable {
		t.Fatalf("one matched and one undecided (retryable), got %+v", first)
	}
	if len(s.recorded) != 0 {
		t.Fatalf("an incomplete batch must not be recorded as the key's result: %+v", s.recorded)
	}

	// The dependency recovers; the same key finishes the batch.
	l.byID["j2"] = stubLedgerEntry{journal: finalizedJournal("e1", exact.Must("1000"))}
	second := decodeBatch(t, postBatch(r, "batch-2", cands...))
	if second.MatchedCount != 2 || second.Incomplete {
		t.Fatalf("the resumed batch is complete: %+v", second)
	}
	if !second.Results[0].Replayed || second.Results[1].Replayed {
		t.Errorf("l1 was applied by the first attempt (replayed), l2 only now: %+v", second.Results)
	}
	if second.OperationID != first.OperationID {
		t.Errorf("the operation id is deterministic across attempts")
	}
	if len(s.recorded) != 1 {
		t.Errorf("now the batch is recorded once: %+v", s.recorded)
	}
	if s.matchCalls != 2 {
		t.Errorf("each line is allocated exactly once across both attempts, got %d store matches", s.matchCalls)
	}
}

func TestAutoMatch_RefusedCandidateIsFinalNotRetryable(t *testing.T) {
	s, l := autoMatchFixture()
	l.byID = map[string]stubLedgerEntry{"j1": {err: ledger.ErrJournalNotFound}}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, l)
	resp := decodeBatch(t, postBatch(r, "batch-3", domain.AutoMatchCandidate{StatementLineID: "l1", JournalID: "j1"}))
	if resp.Incomplete || resp.Results[0].Retryable || resp.SkippedCount != 1 {
		t.Fatalf("a journal the ledger does not know is a final refusal: %+v", resp)
	}
	if len(s.recorded) != 1 {
		t.Errorf("a fully decided batch is recorded, refusals included")
	}
}
