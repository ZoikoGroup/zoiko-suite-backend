package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/close"
	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/handler"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
)

// ── ACC-04 Posting Engine ────────────────────────────────────────────────────

// recordingAuthZ captures which action was checked, so a test can assert the
// posting engine's own actions are distinct from the journal lifecycle's —
// the spec requires reversal in particular be a separately-authorized
// correction command, and an action name nothing asserts is one a later
// refactor can silently collapse into another.
type recordingAuthZ struct {
	seen []string
	err  error
}

func (a *recordingAuthZ) CheckAllowed(_ context.Context, _, _, actionType string) error {
	a.seen = append(a.seen, actionType)
	return a.err
}

// countingClose fails the Nth CheckPeriodOpen call and every one after it —
// the only way to reproduce the spec's own "closed period race during
// commit": the period is open when the journal is created and locked by the
// time it is actually posted.
type countingClose struct {
	calls    int
	failFrom int
	err      error
}

func (c *countingClose) CheckPeriodOpen(_ context.Context, _, _, _ string) error {
	c.calls++
	if c.failFrom > 0 && c.calls >= c.failFrom {
		return c.err
	}
	return nil
}

func newRouterWithRecordingAuthZ(s *stubStore, p *stubPublisher, a *recordingAuthZ) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, p, a, &stubClose{}, zap.NewNop())
	handler.RegisterRoutes(r, h)
	return r
}

func validPostEventReq() domain.PostAccountingEventRequest {
	debitKey, creditKey := "GL_TEST_DEBIT", "GL_TEST_CREDIT"
	return domain.PostAccountingEventRequest{
		LegalEntityID:       "e1",
		FiscalPeriod:        "2026-07",
		Description:         "revenue recognized",
		SourceEventID:       "src-evt-1",
		CorrelationID:       "corr-post-1",
		TransactionCurrency: "USD",
		DocumentDate:        domain.NewDate(2026, 7, 1),
		Lines: []domain.PostingEventLineInput{
			{MappingKey: &debitKey, DebitAmount: domain.MustAmount("100")},
			{MappingKey: &creditKey, CreditAmount: domain.MustAmount("100")},
		},
	}
}

func TestPostAccountingEvent_CommitsAndFinalizesTheJournal(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var exec domain.PostingExecution
	if err := json.Unmarshal(rec.Body.Bytes(), &exec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if exec.Status != domain.PostingExecutionStatusCommitted {
		t.Errorf("expected COMMITTED, got %q (failure_reason=%v)", exec.Status, exec.FailureReason)
	}
	if exec.JournalID == nil {
		t.Fatal("expected the execution to name the journal it committed")
	}
	// The whole point of ACC-04: the ledger entry itself is FINALIZED, not
	// left as a draft for someone else to post.
	journal := s.journals[*exec.JournalID]
	if journal == nil || journal.Status != domain.JournalStatusFinalized {
		t.Fatalf("expected the journal to be FINALIZED, got %+v", journal)
	}
	if journal.SourceEventID == nil || *journal.SourceEventID != "src-evt-1" {
		t.Errorf("expected the source event carried onto the journal for lineage, got %v", journal.SourceEventID)
	}
}

// Negative path #1 (verbatim): "Duplicate source event ... no unauthorized
// or duplicate accounting consequence."
func TestPostAccountingEvent_DuplicateSourceEvent_ReturnsPriorResultAndPostsOnce(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	first := doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")
	if first.Code != http.StatusCreated {
		t.Fatalf("first post failed: %d %s", first.Code, first.Body.String())
	}
	var firstExec domain.PostingExecution
	_ = json.Unmarshal(first.Body.Bytes(), &firstExec)

	replay := doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")
	if replay.Code != http.StatusOK {
		t.Fatalf("expected 200 on replay, got %d: %s", replay.Code, replay.Body.String())
	}
	var replayExec domain.PostingExecution
	_ = json.Unmarshal(replay.Body.Bytes(), &replayExec)
	if replayExec.ExecutionID != firstExec.ExecutionID {
		t.Errorf("expected the PRIOR execution back, got a new one (%s vs %s)", replayExec.ExecutionID, firstExec.ExecutionID)
	}
	if len(s.postingExecutions) != 1 {
		t.Errorf("expected exactly 1 posting execution, got %d", len(s.postingExecutions))
	}
	if len(s.journals) != 1 {
		t.Errorf("expected exactly 1 journal — a duplicate source event must not post twice, got %d", len(s.journals))
	}
}

// Negative path #2 (verbatim): "Posting rule ambiguity." ACC-02 is the only
// account-resolution authority, so a line with no mapping key is ambiguous
// even if it names an account code.
func TestPostAccountingEvent_LineNamingNoMappingKey_Returns422(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	req := validPostEventReq()
	req.Lines[0].MappingKey = nil

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", req, "svc-ap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
}

// Regression: the pre-ACC-02 contract accepted a raw account_code. It must
// now fail closed — the unknown field is ignored, leaving no mapping key, so
// nothing resolves and nothing posts.
func TestPostAccountingEvent_LegacyAccountCodeOnly_Returns422AndPostsNothing(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	body := map[string]any{
		"legal_entity_id": "e1", "fiscal_period": "2026-07",
		"description": "raw account code bypass", "source_event_id": "src-legacy-codes",
		"correlation_id": "corr-legacy-codes", "transaction_currency": "USD",
		"document_date": "2026-07-01",
		"lines": []any{
			map[string]any{"account_code": "1000", "debit_amount": 100},
			map[string]any{"account_code": "4000", "credit_amount": 100},
		},
	}

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", body, "svc-ap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.journals) != 0 || len(s.postingExecutions) != 0 {
		t.Errorf("a raw-account-code posting must post nothing, got %d journals / %d executions",
			len(s.journals), len(s.postingExecutions))
	}
}

func TestPostAccountingEvent_UnresolvableMappingKey_Returns422(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	req := validPostEventReq()
	key := "EXPENSE_CATEGORY:NEVER_MAPPED"
	req.Lines[0].MappingKey = &key

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", req, "svc-ap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.journals) != 0 {
		t.Errorf("a mapping_key that resolves to nothing must post nothing, got %d journals", len(s.journals))
	}
}

// Real ACC-02 integration: a caller may post against a business concept and
// let the posting engine resolve it, which is the whole reason ACC-02's
// mapping registry exists.
func TestPostAccountingEvent_ResolvesMappingKeyThroughACC02(t *testing.T) {
	s := newStubStore()
	s.accountsByCode["t1|6200-Meals"] = &domain.Account{AccountCode: "6200-Meals", Status: "ACTIVE"}
	s.currentMappings["t1|EXPENSE_CATEGORY:MEALS"] = &domain.AccountMapping{
		TenantID: "t1", MappingKey: "EXPENSE_CATEGORY:MEALS", AccountCode: "6200-Meals",
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	req := validPostEventReq()
	key := "EXPENSE_CATEGORY:MEALS"
	req.Lines[0].MappingKey = &key

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", req, "svc-ap")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var exec domain.PostingExecution
	_ = json.Unmarshal(rec.Body.Bytes(), &exec)

	lines := s.lines[*exec.JournalID]
	if len(lines) == 0 || lines[0].AccountCode != "6200-Meals" {
		t.Fatalf("expected the mapping to resolve to 6200-Meals on the posted line, got %+v", lines)
	}
	// ExplainPosting's own data: the trace must say HOW the account was reached.
	if !strings.Contains(exec.CalculationTrace, "mapping_key:EXPENSE_CATEGORY:MEALS -\\u003e account_code:6200-Meals") &&
		!strings.Contains(exec.CalculationTrace, "mapping_key:EXPENSE_CATEGORY:MEALS -> account_code:6200-Meals") {
		t.Errorf("expected the calculation trace to record the rule resolution, got %q", exec.CalculationTrace)
	}
}

// TestPostAccountingEvent_DraftOrApprovedMapping_Returns422 proves the
// governed lifecycle actually gates posting, not just the API surface that
// creates a mapping: a mapping that is DRAFT, or APPROVED but not yet
// ACTIVE, must not be resolvable by the posting path at all — it is not in
// s.currentMappings (the stub's ACTIVE-only index, mirroring
// GetCurrentAccountMapping's status = 'ACTIVE' filter), so it fails closed
// exactly like an unmapped key.
func TestPostAccountingEvent_DraftOrApprovedMapping_Returns422(t *testing.T) {
	s := newStubStore()
	s.accountsByCode["t1|6200-Meals"] = &domain.Account{AccountCode: "6200-Meals", Status: "ACTIVE"}
	draft := &domain.AccountMapping{
		AccountMappingID: "m-1", TenantID: "t1", MappingKey: "EXPENSE_CATEGORY:MEALS",
		AccountCode: "6200-Meals", CreatedByPrincipalID: "author-1",
	}
	if _, err := s.CreateMapping(context.Background(), draft, "idem-create-1"); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	req := validPostEventReq()
	key := "EXPENSE_CATEGORY:MEALS"
	req.Lines[0].MappingKey = &key

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", req, "svc-ap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a DRAFT mapping must not be postable: expected 422, got %d: %s", rec.Code, rec.Body.String())
	}

	if _, _, err := s.ApproveMapping(context.Background(), "t1", "m-1", "approver-2", "idem-approve-1", ""); err != nil {
		t.Fatalf("ApproveMapping: %v", err)
	}
	rec = doRequest(r, http.MethodPost, "/v1/postings/events", req, "svc-ap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("an APPROVED-but-not-ACTIVE mapping must not be postable either: expected 422, got %d: %s", rec.Code, rec.Body.String())
	}

	activated, _, err := s.ActivateMapping(context.Background(), "t1", "m-1", time.Time{}, "idem-activate-1", "")
	if err != nil {
		t.Fatalf("ActivateMapping: %v", err)
	}
	rec = doRequest(r, http.MethodPost, "/v1/postings/events", req, "svc-ap")
	if rec.Code != http.StatusCreated {
		t.Fatalf("an ACTIVE mapping must now be postable: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var exec domain.PostingExecution
	_ = json.Unmarshal(rec.Body.Bytes(), &exec)
	if !strings.Contains(exec.CalculationTrace, "account_mapping_id:"+activated.AccountMappingID) {
		t.Errorf("expected the calculation trace to evidence the specific mapping VERSION used, got %q", exec.CalculationTrace)
	}
}

// Negative path #4 (verbatim): "Closed period race during commit." The
// period is open when the journal is created and LOCKED by the time the
// posting is actually committed.
func TestPostAccountingEvent_CloseReviewRefusesOrdinaryEvent(t *testing.T) {
	s := newStubStore()
	closeClient := &countingClose{failFrom: 1, err: domain.ErrCloseJournalsOnly}
	r := newRouterWithClose(s, &stubPublisher{}, &stubAuthZ{}, closeClient)

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("ordinary event in CLOSE_REVIEW must be refused with 412, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"error":"period_locked"`) {
		t.Fatalf("ordinary event must keep the existing period_locked refusal, got %s", rec.Body.String())
	}
	if len(s.journals) != 0 {
		t.Fatalf("a refused ordinary event must not create a journal, got %d", len(s.journals))
	}
}

func TestPostAccountingEvent_ClosedPeriodRaceDuringCommit_BlocksAndRecordsFailure(t *testing.T) {
	s := newStubStore()
	// Call 1 = the pre-create check (open); call 2 = the re-check immediately
	// before FINALIZED (locked).
	closeClient := &countingClose{failFrom: 2, err: domain.ErrPeriodLocked}
	r := newRouterWithClose(s, &stubPublisher{}, &stubAuthZ{}, closeClient)

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")
	if rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 period_locked, got %d: %s", rec.Code, rec.Body.String())
	}
	if closeClient.calls < 2 {
		t.Fatalf("expected the period to be re-checked before the commit, got %d checks", closeClient.calls)
	}
	// No journal may be left FINALIZED, and the execution must say plainly
	// that it failed — never left silently in SUBMITTED.
	for _, j := range s.journals {
		if j.Status == domain.JournalStatusFinalized {
			t.Errorf("a journal was finalized into a locked period: %+v", j)
		}
	}
	if len(s.postingExecutions) != 1 {
		t.Fatalf("expected 1 execution recorded, got %d", len(s.postingExecutions))
	}
	for _, e := range s.postingExecutions {
		if e.Status != domain.PostingExecutionStatusFailed && e.Status != domain.PostingExecutionStatusQuarantined {
			t.Errorf("expected the execution to be FAILED/QUARANTINED, got %q", e.Status)
		}
		if e.FailureReason == nil {
			t.Error("expected a recorded failure reason")
		}
	}
}

func TestPostAccountingEvent_UnbalancedLines_QuarantinesRatherThanPosts(t *testing.T) {
	s := newStubStore()
	s.debitTotal, s.creditTotal = domain.MustAmount("100.00"), domain.MustAmount("90.00") // the store's own exact disagreement
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 unbalanced, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, e := range s.postingExecutions {
		if e.Status != domain.PostingExecutionStatusQuarantined {
			t.Errorf("an unbalanced posting needs a human, so it must QUARANTINE, got %q", e.Status)
		}
	}
	for _, j := range s.journals {
		if j.Status == domain.JournalStatusFinalized {
			t.Error("an unbalanced journal must never reach FINALIZED")
		}
	}
}

func TestPostApprovedJournal_PendingJournal_RefusedRatherThanSilentlyValidated(t *testing.T) {
	s := newStubStore()
	s.journals["j-pending"] = &domain.JournalHeader{
		JournalID: "j-pending", TenantID: testTenantID, LegalEntityID: "e1",
		FiscalPeriod: "2026-07", Status: domain.JournalStatusPending,
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/journals",
		domain.PostApprovedJournalRequest{JournalID: "j-pending"}, "svc-ap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.journals["j-pending"].Status != domain.JournalStatusPending {
		t.Errorf("the journal must be left untouched, got %q", s.journals["j-pending"].Status)
	}
}

func TestPostApprovedJournal_ValidatedJournal_CommitsWithExecutionRecord(t *testing.T) {
	s := newStubStore()
	s.journals["j-validated"] = &domain.JournalHeader{
		JournalID: "j-validated", TenantID: testTenantID, LegalEntityID: "e1",
		FiscalPeriod: "2026-07", Status: domain.JournalStatusValidated,
		// Completed ACC-03's own approval workflow — the real precondition
		// PostApprovedJournal now checks, not just JournalStatus.
		ApprovalStatus: domain.ApprovalStatusPostingRequested,
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/journals",
		domain.PostApprovedJournalRequest{JournalID: "j-validated"}, "svc-ap")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.journals["j-validated"].Status != domain.JournalStatusFinalized {
		t.Errorf("expected FINALIZED, got %q", s.journals["j-validated"].Status)
	}
	// The ACC-03/ACC-04 integration point: committing the ledger entry
	// must also close the loop back to ACC-03's own lifecycle.
	if s.journals["j-validated"].ApprovalStatus != domain.ApprovalStatusPosted {
		t.Errorf("expected ApprovalStatus POSTED, got %q", s.journals["j-validated"].ApprovalStatus)
	}
	if len(s.postingExecutions) != 1 {
		t.Fatalf("expected the commit to leave a posting execution record, got %d", len(s.postingExecutions))
	}
}

// The real ACC-03/ACC-04 integration point: a VALIDATED journal that never
// went through ACC-03's RequestPosting step must be refused, not silently
// posted. Before this gate existed, PostApprovedJournal accepted ANY
// VALIDATED journal — the spec's own "Dependencies: ... ACC-04" line
// requires the posting engine actually depend on ACC-03 having run.
func TestPostApprovedJournal_ValidatedButNeverRequestedPosting_Refused(t *testing.T) {
	s := newStubStore()
	s.journals["j-validated"] = &domain.JournalHeader{
		JournalID: "j-validated", TenantID: testTenantID, LegalEntityID: "e1",
		FiscalPeriod: "2026-07", Status: domain.JournalStatusValidated,
		ApprovalStatus: domain.ApprovalStatusApproved, // approved, but RequestPosting never called
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/journals",
		domain.PostApprovedJournalRequest{JournalID: "j-validated"}, "svc-ap")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.journals["j-validated"].Status != domain.JournalStatusValidated {
		t.Error("the journal must be left untouched")
	}
}

// The spec's own words: "reversal requires authorized correction command."
func TestCreateReversalPosting_UsesItsOwnCorrectionAction(t *testing.T) {
	s := newStubStore()
	s.journals["j-final"] = &domain.JournalHeader{
		JournalID: "j-final", TenantID: testTenantID, LegalEntityID: "e1",
		FiscalPeriod: "2026-07", Status: domain.JournalStatusFinalized,
	}
	s.lines["j-final"] = []domain.JournalLine{
		{AccountCode: "1000", DebitAmount: domain.MustAmount("100")},
		{AccountCode: "4000", CreditAmount: domain.MustAmount("100")},
	}
	authz := &recordingAuthZ{}
	r := newRouterWithRecordingAuthZ(s, &stubPublisher{}, authz)

	rec := doRequest(r, http.MethodPost, "/v1/postings/reversals",
		domain.CreateReversalPostingRequest{OriginalJournalID: "j-final", Reason: "wrong account"}, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(authz.seen) == 0 || authz.seen[0] != "GL_POSTING_REVERSE" {
		t.Fatalf("expected GL_POSTING_REVERSE to gate a reversal, got %v", authz.seen)
	}
	// The reversing journal must be the exact debit/credit inverse.
	var exec domain.PostingExecution
	_ = json.Unmarshal(rec.Body.Bytes(), &exec)
	reversingLines := s.lines[*exec.JournalID]
	if len(reversingLines) != 2 || reversingLines[0].CreditAmount != domain.MustAmount("100") || reversingLines[1].DebitAmount != domain.MustAmount("100") {
		t.Fatalf("expected an exact inverse, got %+v", reversingLines)
	}
}

func TestPostAccountingEvent_UsesTheExecuteActionNotTheJournalCreateAction(t *testing.T) {
	authz := &recordingAuthZ{}
	r := newRouterWithRecordingAuthZ(newStubStore(), &stubPublisher{}, authz)

	doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")
	if len(authz.seen) == 0 || authz.seen[0] != "GL_POSTING_EXECUTE" {
		t.Fatalf("expected GL_POSTING_EXECUTE, got %v", authz.seen)
	}
}

func TestReprocessFailedPosting_AlreadyCommitted_Refused(t *testing.T) {
	s := newStubStore()
	journalID := "j-1"
	s.postingExecutions["x-1"] = &domain.PostingExecution{
		ExecutionID: "x-1", TenantID: testTenantID, LegalEntityID: "e1",
		Status: domain.PostingExecutionStatusCommitted, JournalID: &journalID,
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/x-1/reprocess", nil, "principal-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestReprocessFailedPosting_FailedWithJournal_RetriesTheCommit(t *testing.T) {
	s := newStubStore()
	journalID := "j-validated"
	s.journals[journalID] = &domain.JournalHeader{
		JournalID: journalID, TenantID: testTenantID, LegalEntityID: "e1",
		FiscalPeriod: "2026-07", Status: domain.JournalStatusValidated,
	}
	reason := "period was locked at commit time"
	s.postingExecutions["x-1"] = &domain.PostingExecution{
		ExecutionID: "x-1", TenantID: testTenantID, LegalEntityID: "e1",
		Status: domain.PostingExecutionStatusFailed, JournalID: &journalID, FailureReason: &reason,
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/x-1/reprocess", nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.journals[journalID].Status != domain.JournalStatusFinalized {
		t.Errorf("expected the retry to finalize the journal, got %q", s.journals[journalID].Status)
	}
	if s.postingExecutions["x-1"].Status != domain.PostingExecutionStatusCommitted {
		t.Errorf("expected COMMITTED after a successful reprocess, got %q", s.postingExecutions["x-1"].Status)
	}
}

// stageFailedWithJournal is an execution whose journal was created but whose commit failed.
func stageFailedWithJournal(s *stubStore, journalStatus domain.JournalStatus) (journalID, reason string) {
	journalID, reason = "j-1", "period was locked at commit time"
	s.journals[journalID] = &domain.JournalHeader{
		JournalID: journalID, TenantID: testTenantID, LegalEntityID: "e1",
		FiscalPeriod: "2026-07", Status: journalStatus,
	}
	s.postingExecutions["x-1"] = &domain.PostingExecution{
		ExecutionID: "x-1", TenantID: testTenantID, LegalEntityID: "e1",
		Status: domain.PostingExecutionStatusFailed, JournalID: &journalID, FailureReason: &reason,
	}
	return journalID, reason
}

// The stub's getters hand out the stored pointer; a database gives each request its own
// copy. A concurrent request is therefore staged by REPLACING the stored rows, so the
// handler keeps the stale copy it read, exactly as it would against Postgres.
func setJournalStatus(s *stubStore, journalID string, st domain.JournalStatus) {
	j := *s.journals[journalID]
	j.Status = st
	s.journals[journalID] = &j
}

// ID-12. Two reprocesses read the same FAILED execution and the other one finalizes the
// journal and records COMMITTED first. This one must answer with that stored result, not
// 503, and must neither write FAILED over COMMITTED nor replace the winner's commit time.
func TestReprocessFailedPosting_TheLoserOfARaceAnswersWithTheCommittedResult(t *testing.T) {
	for _, start := range []domain.JournalStatus{domain.JournalStatusValidated, domain.JournalStatusPending} {
		t.Run(string(start), func(t *testing.T) {
			s := newStubStore()
			journalID, _ := stageFailedWithJournal(s, start)
			won := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
			s.beforeTransition = func() {
				s.beforeTransition = nil
				setJournalStatus(s, journalID, domain.JournalStatusFinalized)
				x := *s.postingExecutions["x-1"]
				x.Status, x.CommittedAt, x.FailureReason = domain.PostingExecutionStatusCommitted, &won, nil
				s.postingExecutions["x-1"] = &x
			}
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

			rec := doRequest(r, http.MethodPost, "/v1/postings/x-1/reprocess", nil, "principal-1")
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 with the committed result, got %d: %s", rec.Code, rec.Body.String())
			}
			got := s.postingExecutions["x-1"]
			if got.Status != domain.PostingExecutionStatusCommitted || got.FailureReason != nil {
				t.Fatalf("the loser overwrote the winner: status %q, reason %v", got.Status, got.FailureReason)
			}
			if got.CommittedAt == nil || !got.CommittedAt.Equal(won) {
				t.Errorf("the winner's commit time must stand, got %v", got.CommittedAt)
			}
			var body domain.PostingExecution
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if body.Status != domain.PostingExecutionStatusCommitted || body.CommittedAt == nil || !body.CommittedAt.Equal(won) {
				t.Errorf("the response must be the stored committed execution, got %+v", body)
			}
		})
	}
}

// ID-12. The winner finalized the journal but did not record COMMITTED (it crashed, or is
// about to): the loser completes the record instead of failing it.
func TestReprocessFailedPosting_TheLoserCompletesAWinnerThatDidNotRecordItsCommit(t *testing.T) {
	s := newStubStore()
	journalID, _ := stageFailedWithJournal(s, domain.JournalStatusValidated)
	s.beforeTransition = func() {
		s.beforeTransition = nil
		setJournalStatus(s, journalID, domain.JournalStatusFinalized)
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/x-1/reprocess", nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	got := s.postingExecutions["x-1"]
	if got.Status != domain.PostingExecutionStatusCommitted || got.JournalID == nil || *got.JournalID != journalID || got.FailureReason != nil {
		t.Errorf("expected COMMITTED against %s with no failure reason, got %+v", journalID, got)
	}
}

// ID-12. The other reprocess has moved the journal but not finished: this one steps back
// with 409 and leaves the execution exactly as it was.
func TestReprocessFailedPosting_ARaceStillInProgressIsAConflictAndChangesNothing(t *testing.T) {
	s := newStubStore()
	journalID, reason := stageFailedWithJournal(s, domain.JournalStatusPending)
	s.beforeTransition = func() {
		s.beforeTransition = nil
		setJournalStatus(s, journalID, domain.JournalStatusValidated)
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/x-1/reprocess", nil, "principal-1")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "reprocess_in_progress") {
		t.Fatalf("expected 409 reprocess_in_progress, got %d: %s", rec.Code, rec.Body.String())
	}
	got := s.postingExecutions["x-1"]
	if got.Status != domain.PostingExecutionStatusFailed || got.FailureReason == nil || *got.FailureReason != reason {
		t.Errorf("the execution must be untouched, got status %q reason %v", got.Status, got.FailureReason)
	}
}

// A refused transition that is not a race (the journal is still where we read it, so the
// store itself refused) keeps failing the execution, as before ID-12.
func TestReprocessFailedPosting_AStoreFailureStillFailsTheExecution(t *testing.T) {
	s := newStubStore()
	stageFailedWithJournal(s, domain.JournalStatusValidated)
	s.transitionErr = domain.ErrStoreUnavailable
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/x-1/reprocess", nil, "principal-1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := s.postingExecutions["x-1"]; got.Status != domain.PostingExecutionStatusFailed || got.FailureReason == nil {
		t.Errorf("expected FAILED with the new reason, got %+v", got)
	}
}

func TestReprocessFailedPosting_NoJournalEverCreated_RefusesRatherThanGuessing(t *testing.T) {
	s := newStubStore()
	reason := "store was down"
	s.postingExecutions["x-1"] = &domain.PostingExecution{
		ExecutionID: "x-1", TenantID: testTenantID, LegalEntityID: "e1",
		Status: domain.PostingExecutionStatusFailed, FailureReason: &reason,
	}
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	rec := doRequest(r, http.MethodPost, "/v1/postings/x-1/reprocess", nil, "principal-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestVerifyPostingUniqueness_ReportsWhetherASourceEventAlreadyPosted(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	before := doRequest(r, http.MethodGet, "/v1/postings/verify-uniqueness?source_event_id=src-evt-1", nil, "svc-ap")
	if before.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", before.Code)
	}
	var body map[string]bool
	_ = json.Unmarshal(before.Body.Bytes(), &body)
	if body["exists"] {
		t.Error("expected exists=false before anything was posted")
	}

	doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")

	after := doRequest(r, http.MethodGet, "/v1/postings/verify-uniqueness?source_event_id=src-evt-1", nil, "svc-ap")
	_ = json.Unmarshal(after.Body.Bytes(), &body)
	if !body["exists"] {
		t.Error("expected exists=true once the source event had posted")
	}
}

func TestGetPostingBySource_ReturnsTheExecutionForASourceEvent(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")

	rec := doRequest(r, http.MethodGet, "/v1/postings/by-source?source_event_id=src-evt-1", nil, "svc-ap")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var exec domain.PostingExecution
	_ = json.Unmarshal(rec.Body.Bytes(), &exec)
	if exec.SourceEventID == nil || *exec.SourceEventID != "src-evt-1" {
		t.Fatalf("expected the execution for src-evt-1, got %+v", exec)
	}
}

func TestGetPostingExecution_NotFound_Returns404(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, "/v1/postings/does-not-exist", nil, "principal-1")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

// ── Spec s5.1 / s8.1 mandatory fields on PostAccountingEvent ────────────────

func TestPostAccountingEvent_CarriesCurrencyDatesAndType(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	req := validPostEventReq()
	req.PostingDate = domain.NewDate(2026, 7, 5)

	rec := doRequest(r, http.MethodPost, "/v1/postings/events", req, "svc-ap")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.journals) != 1 {
		t.Fatalf("expected 1 journal, got %d", len(s.journals))
	}
	for _, j := range s.journals {
		if j.CurrencyCode != "USD" || j.JournalType == "" || j.JournalType == domain.JournalTypeUnspecified {
			t.Errorf("header missing currency/type: %+v", j)
		}
		if j.TransactionDate.String() != "2026-07-01" || j.PostingDate.String() != "2026-07-05" {
			t.Errorf("dates not carried: txn=%s posting=%s", j.TransactionDate, j.PostingDate)
		}
	}
}

func TestPostAccountingEvent_PostingDateDefaultsToDocumentDate(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/postings/events", validPostEventReq(), "svc-ap")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	for _, j := range s.journals {
		if j.PostingDate.String() != "2026-07-01" {
			t.Errorf("posting_date should default to document_date, got %s", j.PostingDate)
		}
	}
}

func TestPostAccountingEvent_InvalidMandatoryFields_Return400(t *testing.T) {
	cases := map[string]func(*domain.PostAccountingEventRequest){
		"missing currency":   func(q *domain.PostAccountingEventRequest) { q.TransactionCurrency = "" },
		"lowercase currency": func(q *domain.PostAccountingEventRequest) { q.TransactionCurrency = "usd" },
		"long currency":      func(q *domain.PostAccountingEventRequest) { q.TransactionCurrency = "USDX" },
		"missing document":   func(q *domain.PostAccountingEventRequest) { q.DocumentDate = domain.Date{} },
		"posting before doc": func(q *domain.PostAccountingEventRequest) { q.PostingDate = domain.NewDate(2026, 6, 30) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStubStore()
			r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
			req := validPostEventReq()
			mutate(&req)
			rec := doRequest(r, http.MethodPost, "/v1/postings/events", req, "svc-ap")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
			}
			if len(s.journals) != 0 || len(s.postingExecutions) != 0 {
				t.Errorf("a rejected request must post nothing")
			}
		})
	}
}

func TestPostAccountingEvent_MalformedDate_Returns400(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	body := map[string]any{
		"legal_entity_id": "e1", "fiscal_period": "2026-07", "source_event_id": "s", "correlation_id": "c",
		"transaction_currency": "USD", "document_date": "07/01/2026",
	}
	rec := doRequest(r, http.MethodPost, "/v1/postings/events", body, "svc-ap")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func (c *countingClose) CheckPeriodOpenAt(ctx context.Context, tenantID string, ref close.PeriodRef) error {
	return c.CheckPeriodOpen(ctx, tenantID, ref.LegalEntityID, ref.PeriodName)
}
