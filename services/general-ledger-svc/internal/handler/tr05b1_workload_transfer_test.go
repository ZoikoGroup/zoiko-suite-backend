package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/workload"
)

// Tracker TR-05b1 (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B36): treasury-svc's workload posts a settled
// cross-entity transfer's own journal, exactly that and nothing else, with its authorization lineage.

const settledTransfer = "6f1c2d3e-4b5a-4c7d-8e9f-0a1b2c3d4e5f"

var errOutage = errors.New("connection refused")

// transferMappings adds the two mapping keys a treasury transfer's journal resolves through.
func transferMappings(s *stubStore) {
	for code, key := range map[string]string{"1100": "TREASURY_TRANSFER_SOURCE", "1200": "TREASURY_TRANSFER_TARGET"} {
		s.currentMappings[testTenantID+"|"+key] = &domain.AccountMapping{TenantID: testTenantID, MappingKey: key, AccountCode: code}
	}
}

func transferLineage() *domain.PostingLineage {
	return &domain.PostingLineage{
		Authorizations: []domain.LineageAuthorization{
			{Role: "MAKER", PrincipalID: "maker-1"}, {Role: "APPROVER", PrincipalID: "approver-1"},
			{Role: "AUTHORIZER", PrincipalID: "authorizer-1"}, {Role: "EXECUTOR", PrincipalID: "executor-1"},
		},
		Evidence: []domain.LineageEvidence{
			{Kind: "PAYMENT_ATTEMPT", Ref: "att-1"}, {Kind: "DEBIT_LEG", Ref: "settlement-1"}, {Kind: "CREDIT_LEG", Ref: "credit-1"},
		},
	}
}

// transferJournal is the request treasury's workload sends for a settled transfer.
func transferJournal() domain.PostAccountingEventRequest {
	src, tgt := "TREASURY_TRANSFER_SOURCE", "TREASURY_TRANSFER_TARGET"
	return domain.PostAccountingEventRequest{
		LegalEntityID: "e1", FiscalPeriod: "2026-07", Description: "Treasury transfer " + settledTransfer,
		SourceEventID: settledTransfer, CorrelationID: "corr-transfer-1", TransactionCurrency: "USD",
		DocumentDate: domain.NewDate(2026, 7, 1), PostingDate: domain.NewDate(2026, 7, 1),
		Lines: []domain.PostingEventLineInput{
			{MappingKey: &src, CreditAmount: domain.MustAmount("250.50")},
			{MappingKey: &tgt, DebitAmount: domain.MustAmount("250.5")},
		},
		Lineage: transferLineage(),
	}
}

func TestTR05b1_TreasuryPostsASettledTransfersJournalAsItself(t *testing.T) {
	s := newStubStore()
	transferMappings(s)
	a := &stubAuthZ{}
	r := newRouter(s, &stubPublisher{}, a)

	res := asTreasury(r, http.MethodPost, "/v1/postings/events", transferJournal())
	if res.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", res.Code, res.Body.String())
	}
	var exec domain.PostingExecution
	if err := json.Unmarshal(res.Body.Bytes(), &exec); err != nil || exec.JournalID == nil {
		t.Fatalf("execution: %v %s", err, res.Body.String())
	}
	stored := s.postingExecutions[exec.ExecutionID]
	if stored.CreatedByPrincipalID != treasuryPrincipal || stored.CreatedByWorkload == nil || *stored.CreatedByWorkload != "treasury-svc" {
		t.Fatalf("the workload is the writer: %+v", stored)
	}
	if stored.Lineage == nil || len(stored.Lineage.Authorizations) != 4 || len(stored.Lineage.Evidence) != 3 {
		t.Fatalf("the lineage is recorded: %+v", stored.Lineage)
	}
	if exec.CreatedByWorkload == nil || exec.Lineage == nil {
		t.Fatalf("the answer carries the workload and the lineage: %s", res.Body.String())
	}
	if j := s.journals[*exec.JournalID]; j == nil || j.Status != domain.JournalStatusFinalized || j.CreatedByPrincipalID != treasuryPrincipal {
		t.Fatalf("journal: %+v", j)
	}
	if !slices.Contains(a.actions, "GL_TREASURY_TRANSFER_POST") || slices.Contains(a.actions, "GL_POSTING_EXECUTE") ||
		slices.Contains(a.actions, "GL_TREASURY_RETURN_CORRECT") {
		t.Fatalf("checked under its own narrow action only: %v", a.actions)
	}

	// The same transfer again (an answer lost, the resumer's next pass) is the same journal, nothing posted twice.
	journals := len(s.journals)
	again := asTreasury(r, http.MethodPost, "/v1/postings/events", transferJournal())
	if again.Code != http.StatusOK || len(s.journals) != journals || !strings.Contains(again.Body.String(), *exec.JournalID) {
		t.Fatalf("replay: %d %s", again.Code, again.Body.String())
	}
	// Its journal says an accounting event posted it (what intercompany checks before pairing).
	jr := asTreasury(r, http.MethodGet, "/v1/journals/"+*exec.JournalID, nil)
	if jr.Code != http.StatusOK || !strings.Contains(jr.Body.String(), `"source_execution_kind":"EVENT"`) {
		t.Fatalf("journal read: %d %s", jr.Code, jr.Body.String())
	}
}

// A journal a person already posted for the transfer (before the switch to the workload) is returned to the workload,
// not posted again; a person still posts without lineage, as before.
func TestTR05b1_APersonsEarlierPostingIsTheWorkloadsAnswer(t *testing.T) {
	s := newStubStore()
	transferMappings(s)
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	person := transferJournal()
	person.Lineage = nil
	first := doRequest(r, http.MethodPost, "/v1/postings/events", person, "treasury-executor")
	if first.Code != http.StatusCreated {
		t.Fatalf("person: %d %s", first.Code, first.Body.String())
	}
	var exec domain.PostingExecution
	_ = json.Unmarshal(first.Body.Bytes(), &exec)
	if s.postingExecutions[exec.ExecutionID].CreatedByWorkload != nil {
		t.Fatal("a person's execution names no workload")
	}
	journals := len(s.journals)
	res := asTreasury(r, http.MethodPost, "/v1/postings/events", transferJournal())
	if res.Code != http.StatusOK || len(s.journals) != journals || !strings.Contains(res.Body.String(), *exec.JournalID) {
		t.Fatalf("the workload gets the person's journal: %d %s", res.Code, res.Body.String())
	}
}

func TestTR05b1_EverythingElseTheWorkloadPostsIsRefused(t *testing.T) {
	src, tgt, other := "TREASURY_TRANSFER_SOURCE", "TREASURY_TRANSFER_TARGET", "GL_TEST_DEBIT"
	line := "line-1"
	for _, c := range []struct {
		name   string
		mutate func(*domain.PostAccountingEventRequest)
		code   int
		errKey string
	}{
		{"another mapping key", func(q *domain.PostAccountingEventRequest) { q.Lines[1].MappingKey = &other }, 403, "workload_scope"},
		{"another credit key", func(q *domain.PostAccountingEventRequest) { q.Lines[0].MappingKey = &other }, 403, "workload_scope"},
		{"a third line", func(q *domain.PostAccountingEventRequest) {
			q.Lines = append(q.Lines, domain.PostingEventLineInput{MappingKey: &tgt, DebitAmount: domain.MustAmount("1")})
		}, 403, "workload_scope"},
		{"one line", func(q *domain.PostAccountingEventRequest) { q.Lines = q.Lines[:1] }, 403, "workload_scope"},
		{"different amounts", func(q *domain.PostAccountingEventRequest) { q.Lines[1].DebitAmount = domain.MustAmount("250.51") }, 403, "workload_scope"},
		{"the sides swapped", func(q *domain.PostAccountingEventRequest) {
			q.Lines[0].MappingKey, q.Lines[1].MappingKey = &tgt, &src
		}, 403, "workload_scope"},
		{"both keys the same", func(q *domain.PostAccountingEventRequest) { q.Lines[1].MappingKey = &src }, 403, "workload_scope"},
		{"a line with both sides", func(q *domain.PostAccountingEventRequest) { q.Lines[0].DebitAmount = domain.MustAmount("1") }, 403, "workload_scope"},
		{"a debit line with both sides", func(q *domain.PostAccountingEventRequest) { q.Lines[1].CreditAmount = domain.MustAmount("1") }, 403, "workload_scope"},
		{"a zero amount", func(q *domain.PostAccountingEventRequest) {
			q.Lines[0].CreditAmount, q.Lines[1].DebitAmount = domain.MustAmount("0"), domain.MustAmount("0")
		}, 403, "workload_scope"},
		{"no mapping key", func(q *domain.PostAccountingEventRequest) { q.Lines[0].MappingKey = nil }, 403, "workload_scope"},
		{"a corrected line without a correction", func(q *domain.PostAccountingEventRequest) { q.Lines[0].CorrectsLineID = &line }, 400, "invalid_line"},
		{"a soft-close override", func(q *domain.PostAccountingEventRequest) {
			q.OverrideSoftClose, q.SoftCloseOverrideReason = true, "late"
		}, 403, "workload_scope"},
		{"a source that is not a UUID", func(q *domain.PostAccountingEventRequest) { q.SourceEventID = "transfer-0001" }, 403, "workload_source"},
		{"an upper-case UUID", func(q *domain.PostAccountingEventRequest) { q.SourceEventID = strings.ToUpper(settledTransfer) }, 403, "workload_source"},
		{"a return's namespace", func(q *domain.PostAccountingEventRequest) { q.SourceEventID = "treasury-return:" + settledTransfer }, 403, "workload_source"},
		{"no lineage", func(q *domain.PostAccountingEventRequest) { q.Lineage = nil }, 400, "invalid_lineage"},
		{"no evidence", func(q *domain.PostAccountingEventRequest) { q.Lineage.Evidence = nil }, 400, "invalid_lineage"},
		{"no authorization", func(q *domain.PostAccountingEventRequest) { q.Lineage.Authorizations = nil }, 400, "invalid_lineage"},
		{"a lower-case role", func(q *domain.PostAccountingEventRequest) { q.Lineage.Authorizations[0].Role = "maker" }, 400, "invalid_lineage"},
		{"a padded principal", func(q *domain.PostAccountingEventRequest) {
			q.Lineage.Authorizations[0].PrincipalID = " maker-1"
		}, 400, "invalid_lineage"},
		{"the same evidence twice", func(q *domain.PostAccountingEventRequest) {
			q.Lineage.Evidence = append(q.Lineage.Evidence, q.Lineage.Evidence[0])
		}, 400, "invalid_lineage"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStore()
			transferMappings(s)
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
			q := transferJournal()
			c.mutate(&q)
			res := asTreasury(r, http.MethodPost, "/v1/postings/events", q)
			if res.Code != c.code || !strings.Contains(res.Body.String(), c.errKey) {
				t.Fatalf("expected %d %s, got %d %s", c.code, c.errKey, res.Code, res.Body.String())
			}
			if len(s.postingExecutions) != 0 || len(s.journals) != 0 {
				t.Fatalf("nothing is recorded: %d executions, %d journals", len(s.postingExecutions), len(s.journals))
			}
		})
	}
}

func TestTR05b1_TheWorkloadsGrantAndAnswer(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		code   int
		errKey string
	}{
		{"no grant on the entity", domain.ErrAuthorizationDenied, 403, "authorization_denied"},
		{"authorization-svc down", errOutage, 503, "authorization_service_unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStore()
			transferMappings(s)
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{err: c.err, denyAction: "GL_TREASURY_TRANSFER_POST"})
			res := asTreasury(r, http.MethodPost, "/v1/postings/events", transferJournal())
			if res.Code != c.code || !strings.Contains(res.Body.String(), c.errKey) || len(s.postingExecutions) != 0 {
				t.Fatalf("expected %d %s, got %d %s", c.code, c.errKey, res.Code, res.Body.String())
			}
		})
	}
	// Another workload has no ordinary event at all.
	s := newStubStore()
	transferMappings(s)
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	res := asWorkload(r, http.MethodPost, "/v1/postings/events", transferJournal(),
		workload.Caller{Workload: "payments-svc", PrincipalID: "sa-payments", TenantID: testTenantID})
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "workload_scope") || len(s.postingExecutions) != 0 {
		t.Fatalf("another workload: %d %s", res.Code, res.Body.String())
	}
	// A person never sends lineage, and nobody sends it with a correction.
	r = newRouter(s, &stubPublisher{}, &stubAuthZ{})
	if res := doRequest(r, http.MethodPost, "/v1/postings/events", transferJournal(), "treasury-executor"); res.Code != http.StatusBadRequest ||
		!strings.Contains(res.Body.String(), "invalid_lineage") {
		t.Fatalf("a person's lineage: %d %s", res.Code, res.Body.String())
	}
	j, rec, cash := tr05dOriginal(s)
	eventPosted(s, j, transferSource, domain.PostingExecutionKindEvent)
	corr := treasuryReturn(j, rec, cash, "treasury-return:r-1")
	corr.Lineage = transferLineage()
	if res := asTreasury(r, http.MethodPost, "/v1/postings/events", corr); res.Code != http.StatusBadRequest ||
		!strings.Contains(res.Body.String(), "invalid_lineage") || len(s.corrections) != 0 {
		t.Fatalf("a correction's lineage: %d %s", res.Code, res.Body.String())
	}
}

// Whatever is already recorded under the transfer's id is the workload's answer only if it is that transfer's
// journal: otherwise the workload could read another source's posting by naming its id.
func TestTR05b1_AnotherPostingUnderTheSourceIsAConflict(t *testing.T) {
	for _, c := range []struct {
		name  string
		prior func() (*domain.PostingExecution, []byte)
	}{
		{"another entity", func() (*domain.PostingExecution, []byte) {
			q := transferJournal()
			q.LegalEntityID = "e2"
			b, _ := json.Marshal(q)
			return &domain.PostingExecution{LegalEntityID: "e2", Kind: domain.PostingExecutionKindEvent}, b
		}},
		{"another amount", func() (*domain.PostingExecution, []byte) {
			q := transferJournal()
			q.Lines[0].CreditAmount, q.Lines[1].DebitAmount = domain.MustAmount("9"), domain.MustAmount("9")
			b, _ := json.Marshal(q)
			return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindEvent}, b
		}},
		{"another currency", func() (*domain.PostingExecution, []byte) {
			q := transferJournal()
			q.TransactionCurrency = "EUR"
			b, _ := json.Marshal(q)
			return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindEvent}, b
		}},
		{"another event's lines", func() (*domain.PostingExecution, []byte) {
			q := validPostEventReq()
			q.SourceEventID = settledTransfer
			b, _ := json.Marshal(q)
			return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindEvent}, b
		}},
		{"a correction", func() (*domain.PostingExecution, []byte) {
			q := transferJournal()
			q.Correction = &domain.PostingCorrection{CorrectsJournalID: "j-0", CorrectionReason: "r", EvidenceRef: "e"}
			b, _ := json.Marshal(q)
			return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindEvent}, b
		}},
		{"an approved journal's execution", func() (*domain.PostingExecution, []byte) {
			b, _ := json.Marshal(transferJournal())
			return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindApprovedJournal}, b
		}},
		{"no request recorded", func() (*domain.PostingExecution, []byte) {
			return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindEvent}, nil
		}},
		{"an unreadable request", func() (*domain.PostingExecution, []byte) {
			return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindEvent}, []byte("{")
		}},
		{"the request's entity differs from the execution's", func() (*domain.PostingExecution, []byte) {
			b, _ := json.Marshal(transferJournal())
			return &domain.PostingExecution{LegalEntityID: "e2", Kind: domain.PostingExecutionKindEvent}, b
		}},
		{"the execution's entity differs from its request's", func() (*domain.PostingExecution, []byte) {
			q := transferJournal()
			q.LegalEntityID = "e2"
			b, _ := json.Marshal(q)
			return &domain.PostingExecution{LegalEntityID: "e1", Kind: domain.PostingExecutionKindEvent}, b
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStore()
			transferMappings(s)
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
			e, payload := c.prior()
			source, j := settledTransfer, uuid.NewString()
			e.ExecutionID, e.TenantID, e.SourceEventID, e.Status, e.JournalID, e.RequestPayload =
				uuid.NewString(), testTenantID, &source, domain.PostingExecutionStatusCommitted, &j, payload
			s.postingExecutions[e.ExecutionID] = e
			s.bySourceEvent[testTenantID+"|"+source] = e.ExecutionID
			res := asTreasury(r, http.MethodPost, "/v1/postings/events", transferJournal())
			if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "source_event_conflict") || strings.Contains(res.Body.String(), j) {
				t.Fatalf("expected 409 without the other journal, got %d %s", res.Code, res.Body.String())
			}
		})
	}
}

// The transfer's execution is read under either workload action (the return correction and the transfer posting
// both read it); a return's own execution only under the return action.
func TestTR05b1_ReadingTheTransfersExecution(t *testing.T) {
	s := newStubStore()
	a := &stubAuthZ{err: domain.ErrAuthorizationDenied}
	r := newRouter(s, &stubPublisher{}, a)
	j, _, _ := tr05dOriginal(s)
	eventPosted(s, j, settledTransfer, domain.PostingExecutionKindEvent)
	ret := uuid.NewString()
	s.postingExecutions[ret] = &domain.PostingExecution{ExecutionID: ret, TenantID: testTenantID, LegalEntityID: "e1",
		Kind: domain.PostingExecutionKindEvent, Status: domain.PostingExecutionStatusCommitted}
	retSource := "treasury-return:r-9"
	s.postingExecutions[ret].SourceEventID = &retSource
	s.bySourceEvent[testTenantID+"|"+retSource] = ret

	read := func(source string) int {
		return asTreasury(r, http.MethodGet, "/v1/postings/by-source?source_event_id="+source, nil).Code
	}
	for _, c := range []struct {
		deny              string
		transfer, return_ int
	}{
		{"GL_TREASURY_RETURN_CORRECT", 200, 403},
		{"GL_TREASURY_TRANSFER_POST", 200, 200},
	} {
		a.denyAction = c.deny
		if got := read(settledTransfer); got != c.transfer {
			t.Fatalf("transfer execution without %s: %d", c.deny, got)
		}
		if got := read(retSource); got != c.return_ {
			t.Fatalf("return execution without %s: %d", c.deny, got)
		}
	}
	// An authorization outage on the first action is an outage, not a fall-through to the second.
	a.err, a.denyAction = errOutage, "GL_TREASURY_TRANSFER_POST"
	a.actions = nil
	if got := read(settledTransfer); got != http.StatusServiceUnavailable || slices.Contains(a.actions, "GL_TREASURY_RETURN_CORRECT") {
		t.Fatalf("outage: %d %v", got, a.actions)
	}
	// A person reads it as before.
	a.err, a.denyAction, a.actions = nil, "", nil
	if res := doRequest(r, http.MethodGet, "/v1/postings/by-source?source_event_id="+settledTransfer, nil, "auditor"); res.Code != 200 ||
		!slices.Contains(a.actions, "GL_POSTING_VIEW") {
		t.Fatalf("person: %d %v", res.Code, a.actions)
	}
}

// The journal read says whether an accounting event wrote the journal; a manual journal carrying a source id is not.
func TestTR05b1_TheJournalReadNamesItsSourceExecution(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	j, _, _ := tr05dOriginal(s)
	eventPosted(s, j, settledTransfer, domain.PostingExecutionKindEvent)
	if res := doRequest(r, http.MethodGet, "/v1/journals/"+j, nil, "auditor"); !strings.Contains(res.Body.String(), `"source_execution_kind":"EVENT"`) {
		t.Fatalf("event journal: %d %s", res.Code, res.Body.String())
	}
	// Another journal naming the same source id (a manual journal) was not written by that execution.
	other, _, _ := tr05dOriginal(s)
	s.journals[other].SourceEventID = func() *string { v := settledTransfer; return &v }()
	if res := doRequest(r, http.MethodGet, "/v1/journals/"+other, nil, "auditor"); res.Code != 200 || strings.Contains(res.Body.String(), "source_execution_kind") {
		t.Fatalf("manual journal: %d %s", res.Code, res.Body.String())
	}
	// A journal with no source id has none; an execution that cannot be read is an outage.
	s.journals[other].SourceEventID = nil
	if res := doRequest(r, http.MethodGet, "/v1/journals/"+other, nil, "auditor"); res.Code != 200 || strings.Contains(res.Body.String(), "source_execution_kind") {
		t.Fatalf("no source: %d %s", res.Code, res.Body.String())
	}
	s.bySourceErr = errOutage
	if res := doRequest(r, http.MethodGet, "/v1/journals/"+j, nil, "auditor"); res.Code != http.StatusServiceUnavailable {
		t.Fatalf("outage: %d %s", res.Code, res.Body.String())
	}
}

// A workload's return correction's execution also names the workload (migration 000046 records it on every execution
// a workload writes).
func TestTR05b1_AWorkloadsCorrectionExecutionNamesTheWorkload(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	j, rec, cash := tr05dOriginal(s)
	eventPosted(s, j, transferSource, domain.PostingExecutionKindEvent)
	res := asTreasury(r, http.MethodPost, "/v1/postings/events", treasuryReturn(j, rec, cash, "treasury-return:r-5"))
	if res.Code != http.StatusCreated {
		t.Fatalf("correction: %d %s", res.Code, res.Body.String())
	}
	exec, err := s.GetPostingExecutionBySource(nil, testTenantID, "treasury-return:r-5")
	if err != nil || exec.CreatedByWorkload == nil || *exec.CreatedByWorkload != "treasury-svc" || exec.Lineage != nil {
		t.Fatalf("the correction's execution: %v %+v", err, exec)
	}
}

// entityAuthZ records every check as action@entity.
type entityAuthZ struct{ checks []string }

func (a *entityAuthZ) CheckAllowed(_ context.Context, _, entity, action string) error {
	a.checks = append(a.checks, action+"@"+entity)
	return nil
}

// The workload's grant is checked on the entity the journal posts to, not on any entity it holds.
func TestTR05b1_TheGrantIsCheckedOnThePostingsEntity(t *testing.T) {
	s := newStubStore()
	transferMappings(s)
	a := &entityAuthZ{}
	r := newRouterWithAuthz(s, a)
	if res := asTreasury(r, http.MethodPost, "/v1/postings/events", transferJournal()); res.Code != http.StatusCreated {
		t.Fatalf("post: %d %s", res.Code, res.Body.String())
	}
	if !slices.Contains(a.checks, "GL_TREASURY_TRANSFER_POST@e1") {
		t.Fatalf("checks: %v", a.checks)
	}
}

// A workload that has no transfer of its own posts linked corrections only; the transfer's shape is not borrowed.
func TestTR05b1_AnotherWorkloadPostsNoTransfer(t *testing.T) {
	s := newStubStore()
	transferMappings(s)
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	res := asWorkload(r, http.MethodPost, "/v1/postings/events", transferJournal(),
		workload.Caller{Workload: "other-svc", PrincipalID: "sa-other", TenantID: testTenantID})
	if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "linked corrections only") {
		t.Fatalf("another workload: %d %s", res.Code, res.Body.String())
	}
}

// Tracker TR-05b2: the exact request treasury-svc's workload sends (pinned in treasury-svc's
// internal/clients/tr05b2_workload_transfer_test.go) is accepted as the transfer's journal.
const treasurysTransferRequest = `{"correlation_id":"corr-t","description":"Treasury transfer 6f1c2d3e-4b5a-4c7d-8e9f-0a1b2c3d4e5f","document_date":"2026-12-18","fiscal_period":"FY27-P09","legal_entity_id":"ent-a","lineage":{"authorizations":[{"principal_id":"maker-1","role":"MAKER"},{"principal_id":"executor-1","role":"EXECUTOR"}],"evidence":[{"kind":"PAYMENT_ATTEMPT","ref":"att-1"},{"kind":"DEBIT_LEG","ref":"stmt-line-9"}]},"lines":[{"credit_amount":250.5,"mapping_key":"TREASURY_TRANSFER_SOURCE"},{"debit_amount":250.5,"mapping_key":"TREASURY_TRANSFER_TARGET"}],"posting_date":"2026-12-18","source_event_id":"6f1c2d3e-4b5a-4c7d-8e9f-0a1b2c3d4e5f","transaction_currency":"USD"}`

func TestTR05b2_TreasurysOwnRequestIsAccepted(t *testing.T) {
	s := newStubStore()
	transferMappings(s)
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	res := asTreasury(r, http.MethodPost, "/v1/postings/events", json.RawMessage(treasurysTransferRequest))
	if res.Code != http.StatusCreated {
		t.Fatalf("treasury's request: %d %s", res.Code, res.Body.String())
	}
	var exec domain.PostingExecution
	if err := json.Unmarshal(res.Body.Bytes(), &exec); err != nil || exec.Lineage == nil || len(exec.Lineage.Authorizations) != 2 ||
		exec.CreatedByWorkload == nil || *exec.CreatedByWorkload != "treasury-svc" {
		t.Fatalf("execution: %v %s", err, res.Body.String())
	}
}
