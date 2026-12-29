package handler_test

// BR-03a: the handler's part of BankMatchGroups. A double claim refused by the
// store is a 409 on every match path (and a skipped candidate in automatic
// matching, not an aborted run); inconsistent match state is a 409; a group
// can be read by id and a line's or counterpart's history listed.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func (s *stubStore) GetMatchGroup(_ context.Context, _, id string) (*domain.MatchGroup, error) {
	if s.matchGroupErr != nil {
		return nil, s.matchGroupErr
	}
	if s.matchGroup == nil || s.matchGroup.MatchGroupID != id {
		return nil, domain.ErrMatchGroupNotFound
	}
	return s.matchGroup, nil
}

func (s *stubStore) ListMatchGroups(_ context.Context, _ string, f domain.MatchGroupFilter) ([]domain.MatchGroup, error) {
	s.matchGroupFilters = append(s.matchGroupFilters, f)
	n := 0
	for _, v := range []string{f.StatementLineID, f.JournalID, f.TransactionID} {
		if v != "" {
			n++
		}
	}
	if n != 1 {
		return nil, domain.ErrInvalidMatchGroupFilter
	}
	if s.matchGroup == nil {
		return []domain.MatchGroup{}, nil
	}
	return []domain.MatchGroup{*s.matchGroup}, nil
}

func unmatchedLine(s *stubStore) {
	s.lines["l1"] = &domain.StatementLine{StatementLineID: "l1", TenantID: "t1", LegalEntityID: "e1", Amount: exact.Must("1000"),
		Status: domain.StatementLineStatusUnmatched, GLCashAccountCode: cashAcct()}
}

func errorCode(t *testing.T, body []byte) string {
	t.Helper()
	var b struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &b)
	return b.Error
}

func TestMatchPaths_DoubleClaimIs409(t *testing.T) {
	for name, path := range map[string]string{
		"direct match": "/v1/statement-lines/l1/match",
		"propose":      "/v1/statement-lines/l1/propose-match",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			unmatchedLine(s)
			s.transitionErr = domain.ErrCounterpartAlreadyMatched
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{journal: finalizedJournal("e1", exact.Must("1000"))})
			rec := doRequest(r, http.MethodPost, path, domain.MatchStatementLineRequest{JournalID: "j1"}, "principal-1")
			if rec.Code != http.StatusConflict || errorCode(t, rec.Body.Bytes()) != "counterpart_already_matched" {
				t.Fatalf("got %d %s, want 409 counterpart_already_matched", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestMatchPaths_InconsistentStateIs409(t *testing.T) {
	s := newStubStore()
	s.lines["l1"] = &domain.StatementLine{StatementLineID: "l1", TenantID: "t1", LegalEntityID: "e1", Amount: exact.Must("1000"),
		Status: domain.StatementLineStatusMatched, GLCashAccountCode: cashAcct()}
	s.transitionErr = domain.ErrMatchGroupMissing
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := doRequest(r, http.MethodPost, "/v1/statement-lines/l1/unmatch", domain.FlagExceptionRequest{Reason: "wrong"}, "principal-1")
	if rec.Code != http.StatusConflict || errorCode(t, rec.Body.Bytes()) != "match_state_inconsistent" {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestGetMatchGroup(t *testing.T) {
	s := newStubStore()
	s.matchGroup = &domain.MatchGroup{MatchGroupID: "g-1", Status: domain.MatchGroupConfirmed, BankTotal: exact.Must("500"),
		BankItems: []domain.MatchGroupBankItem{{StatementLineID: "l1", Amount: exact.Must("500"), Active: true}},
		BookItems: []domain.MatchGroupBookItem{{RefType: domain.MatchRefJournal, RefID: "j1", Amount: exact.Must("500"), Active: true}}}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})

	rec := doRequest(r, http.MethodGet, "/v1/match-groups/g-1", nil, "viewer-1")
	var body map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusOK || string(body["match_group_id"]) != `"g-1"` || string(body["bank_total"]) != "500" {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(r, http.MethodGet, "/v1/match-groups/nope", nil, "viewer-1"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown group: %d", rec.Code)
	}
}

func TestListMatchGroups(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	for _, q := range []string{"statement_line_id=l1", "journal_id=j1", "transaction_id=t1"} {
		if rec := doRequest(r, http.MethodGet, "/v1/match-groups/?"+q, nil, "viewer-1"); rec.Code != http.StatusOK || rec.Body.String() != "[]\n" && rec.Body.String() != "[]" {
			t.Fatalf("%s: got %d %q (an empty history is [] not null)", q, rec.Code, rec.Body.String())
		}
	}
	for _, q := range []string{"", "statement_line_id=l1&journal_id=j1", "bank_account_id=a1"} {
		if rec := doRequest(r, http.MethodGet, "/v1/match-groups/?"+q, nil, "viewer-1"); rec.Code != http.StatusBadRequest {
			t.Fatalf("%q: got %d, want 400", q, rec.Code)
		}
	}
}

// Inside automatic matching a double claim skips that candidate with the
// reason; the run's other candidates are still processed (200, not an error).
func TestRunAutomaticMatching_DoubleClaimIsSkippedWithReason(t *testing.T) {
	s := newStubStore()
	line := domain.StatementLine{StatementLineID: "l1", TenantID: "t1", LegalEntityID: "e1", Amount: exact.Must("1000"),
		Status: domain.StatementLineStatusUnmatched, GLCashAccountCode: cashAcct()}
	s.lines["l1"] = &line
	s.unmatchedInPopulation = []domain.StatementLine{line}
	popID := "pop-1"
	s.runPopulationID = &popID
	s.transitionErr = domain.ErrCounterpartAlreadyMatched
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{journal: finalizedJournal("e1", exact.Must("1000"))})
	req := domain.RunAutomaticMatchingRequest{Candidates: []domain.AutoMatchCandidate{
		{StatementLineID: "l1", JournalID: "j1"}, {StatementLineID: "l-not-in-population", JournalID: "j2"}}}
	rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/auto-match", req, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	var resp domain.RunAutomaticMatchingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.MatchedCount != 0 || resp.SkippedCount != 2 || len(resp.Results) != 2 ||
		resp.Results[0].Reason != domain.ErrCounterpartAlreadyMatched.Error() {
		t.Fatalf("got %+v", resp)
	}
}
