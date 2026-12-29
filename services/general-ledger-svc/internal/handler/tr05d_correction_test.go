package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// Tracker TR-05d1 (CTO directive ZS-FIN-CTO-003 Q8): a linked correction through POST /v1/postings/events. The stub
// mirrors the store's transaction (plan against what is already corrected, then record); the database's own guards and
// the locking are tested against Postgres in internal/store/tr05d_correction_integration_test.go.

func (s *stubStore) correctedOf(journalID string) map[string]domain.Amount {
	out := map[string]domain.Amount{}
	for _, c := range s.corrections {
		if c.CorrectsJournalID != journalID {
			continue
		}
		for _, a := range c.Allocations {
			sum := domain.SumAmounts(out[a.OriginalLineID], a.Amount)
			out[a.OriginalLineID] = domain.MustAmount(sum.FloatString(12))
		}
	}
	return out
}

func (s *stubStore) PostCorrectionJournal(_ context.Context, tenantID string, header *domain.JournalHeader, link *domain.JournalCorrection, plan domain.CorrectionPlanner) (string, bool, error) {
	if s.correctionErr != nil {
		return "", false, s.correctionErr
	}
	for _, c := range s.corrections {
		if c.SourceEventID == link.SourceEventID {
			return c.CorrectionJournalID, false, nil
		}
	}
	orig, ok := s.journals[link.CorrectsJournalID]
	if !ok || orig.TenantID != tenantID {
		return "", false, domain.ErrCorrectionOriginalNotFound
	}
	lines, allocs, err := plan(orig, s.lines[orig.JournalID], s.correctedOf(orig.JournalID))
	if err != nil {
		return "", false, err
	}
	for i := range lines {
		lines[i].JournalLineID, lines[i].JournalID, lines[i].LineNumber = uuid.NewString(), header.JournalID, i+1
	}
	for i := range allocs {
		allocs[i].CorrectionLineID = lines[allocs[i].CorrectionLineIndex].JournalLineID
	}
	stored := *header
	s.journals[header.JournalID], s.lines[header.JournalID] = &stored, lines
	c := *link
	c.CorrectionJournalID, c.TenantID, c.LegalEntityID, c.Allocations = header.JournalID, tenantID, header.LegalEntityID, allocs
	s.corrections = append(s.corrections, c)
	return header.JournalID, true, nil
}

func (s *stubStore) JournalCorrections(_ context.Context, tenantID, journalID string) ([]domain.JournalCorrection, []domain.LineResidual, bool, error) {
	orig, ok := s.journals[journalID]
	if !ok || orig.TenantID != tenantID {
		return nil, nil, false, nil
	}
	out := []domain.JournalCorrection{}
	for _, c := range s.corrections {
		if c.CorrectsJournalID == journalID {
			out = append(out, c)
		}
	}
	return out, domain.Residuals(s.lines[journalID], s.correctedOf(journalID)), true, nil
}

// tr05dOriginal seeds the posted transfer journal of the directive's example: entity A paid 1,000 to B,
// Dr intercompany receivable 1,000 / Cr cash 1,000.
func tr05dOriginal(s *stubStore) (journalID, receivableLine, cashLine string) {
	journalID, receivableLine, cashLine = uuid.NewString(), uuid.NewString(), uuid.NewString()
	s.journals[journalID] = &domain.JournalHeader{JournalID: journalID, TenantID: testTenantID, LegalEntityID: "e1", FiscalPeriod: "2026-07",
		Status: domain.JournalStatusFinalized, CurrencyCode: "USD", PostingDate: domain.NewDate(2026, 7, 1), TransactionDate: domain.NewDate(2026, 7, 1)}
	s.lines[journalID] = []domain.JournalLine{
		{JournalLineID: receivableLine, JournalID: journalID, LineNumber: 1, AccountCode: "1500-IC-REC", DebitAmount: domain.MustAmount("1000")},
		{JournalLineID: cashLine, JournalID: journalID, LineNumber: 2, AccountCode: "1000-CASH", CreditAmount: domain.MustAmount("1000")},
	}
	feeKey := "TREASURY_TRANSFER_RETURN_FEE"
	s.currentMappings[testTenantID+"|"+feeKey] = &domain.AccountMapping{AccountMappingID: "map-fee", MappingKey: feeKey, AccountCode: "6800-BANK-FEES"}
	return journalID, receivableLine, cashLine
}

func ptr(s string) *string { return &s }

// tr05dReturn is the directive's example: a verified gross return of 400 with 10 withheld as a fee borne by A.
func tr05dReturn(journalID, receivableLine, cashLine, source string) domain.PostAccountingEventRequest {
	return domain.PostAccountingEventRequest{
		LegalEntityID: "e1", FiscalPeriod: "2026-08", Description: "transfer return", SourceEventID: source, CorrelationID: "corr-" + source,
		TransactionCurrency: "USD", DocumentDate: domain.NewDate(2026, 8, 3),
		Lines: []domain.PostingEventLineInput{
			{CorrectsLineID: ptr(cashLine), DebitAmount: domain.MustAmount("390")},
			{CorrectsLineID: ptr(cashLine), MappingKey: ptr("TREASURY_TRANSFER_RETURN_FEE"), DebitAmount: domain.MustAmount("10")},
			{CorrectsLineID: ptr(receivableLine), CreditAmount: domain.MustAmount("400")},
		},
		Correction: &domain.PostingCorrection{CorrectsJournalID: journalID, CorrectionType: domain.CorrectionTypeAdjustment,
			CorrectionReason: "transfer returned by the bank", EvidenceRef: "treasury-return:r-1:evidence:v1"},
	}
}

func TestTR05d_PartialReturnWithFee(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	j, rec, cash := tr05dOriginal(s)

	res := doRequest(r, http.MethodPost, "/v1/postings/events", tr05dReturn(j, rec, cash, "treasury-return:r-1"), "svc-treasury")
	if res.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", res.Code, res.Body.String())
	}
	var exec domain.PostingExecution
	_ = json.Unmarshal(res.Body.Bytes(), &exec)
	if exec.Status != domain.PostingExecutionStatusCommitted || exec.JournalID == nil {
		t.Fatalf("execution: %+v", exec)
	}
	h := s.journals[*exec.JournalID]
	if h.Status != domain.JournalStatusFinalized || h.CorrectionOfJournalID == nil || *h.CorrectionOfJournalID != j ||
		h.JournalType != domain.JournalTypeAdjustment || h.CorrelationID != "posting-correction:treasury-return:r-1" {
		t.Fatalf("correcting journal: %+v", h)
	}
	got := map[string]string{}
	for _, l := range s.lines[*exec.JournalID] {
		got[l.AccountCode] = l.DebitAmount.String() + "/" + l.CreditAmount.String()
	}
	if got["1000-CASH"] != "390/0" || got["6800-BANK-FEES"] != "10/0" || got["1500-IC-REC"] != "0/400" {
		t.Fatalf("lines: %v", got)
	}
	if s.journals[j].Status != domain.JournalStatusFinalized {
		t.Fatal("the original is never changed")
	}

	// Residual: 600 of each line remains; the read shows it.
	view := doRequest(r, http.MethodGet, "/v1/journals/"+j+"/corrections", nil, "auditor")
	var out struct {
		Corrections []domain.JournalCorrection `json:"corrections"`
		Lines       []domain.LineResidual      `json:"lines"`
	}
	if view.Code != http.StatusOK || json.Unmarshal(view.Body.Bytes(), &out) != nil || len(out.Corrections) != 1 || len(out.Corrections[0].Allocations) != 3 {
		t.Fatalf("view: %d %s", view.Code, view.Body.String())
	}
	for _, l := range out.Lines {
		if l.Residual.String() != "600" || l.Corrected.String() != "400" {
			t.Fatalf("residual: %+v", l)
		}
	}

	// The same event again is the earlier result; the same id with a different request is a conflict.
	again := doRequest(r, http.MethodPost, "/v1/postings/events", tr05dReturn(j, rec, cash, "treasury-return:r-1"), "svc-treasury")
	if again.Code != http.StatusOK || len(s.corrections) != 1 {
		t.Fatalf("replay: %d %s (%d corrections)", again.Code, again.Body.String(), len(s.corrections))
	}
	changed := tr05dReturn(j, rec, cash, "treasury-return:r-1")
	changed.Correction.EvidenceRef = "treasury-return:r-1:evidence:v2"
	if c := doRequest(r, http.MethodPost, "/v1/postings/events", changed, "svc-treasury"); c.Code != http.StatusConflict {
		t.Fatalf("conflict: %d %s", c.Code, c.Body.String())
	}

	// A second return of 700 would exceed the 600 left.
	over := tr05dReturn(j, rec, cash, "treasury-return:r-2")
	over.Lines = []domain.PostingEventLineInput{
		{CorrectsLineID: ptr(cash), DebitAmount: domain.MustAmount("700")},
		{CorrectsLineID: ptr(rec), CreditAmount: domain.MustAmount("700")},
	}
	if c := doRequest(r, http.MethodPost, "/v1/postings/events", over, "svc-treasury"); c.Code != http.StatusConflict || !strings.Contains(c.Body.String(), "correction_exceeds_residual") {
		t.Fatalf("over residual: %d %s", c.Code, c.Body.String())
	}
	if _, ok := s.bySourceEvent[testTenantID+"|treasury-return:r-2"]; ok {
		t.Fatal("a refused correction records no execution (it would block the close)")
	}
	// The rest, 600, is an ADJUSTMENT (a correction came before), and then nothing remains.
	rest := tr05dReturn(j, rec, cash, "treasury-return:r-3")
	rest.Lines = []domain.PostingEventLineInput{
		{CorrectsLineID: ptr(cash), DebitAmount: domain.MustAmount("600")},
		{CorrectsLineID: ptr(rec), CreditAmount: domain.MustAmount("600")},
	}
	if c := doRequest(r, http.MethodPost, "/v1/postings/events", rest, "svc-treasury"); c.Code != http.StatusCreated {
		t.Fatalf("rest: %d %s", c.Code, c.Body.String())
	}
	// A journal with corrections is not reversed whole.
	s.reverseErr = domain.ErrJournalHasCorrections
	if c := doRequest(r, http.MethodPost, "/v1/postings/reversals", domain.CreateReversalPostingRequest{OriginalJournalID: j, Reason: "x"}, "svc"); c.Code != http.StatusConflict {
		t.Fatalf("reverse a corrected journal: %d %s", c.Code, c.Body.String())
	}
}

func TestTR05d_ExactReversal(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	j, rec, cash := tr05dOriginal(s)
	full := tr05dReturn(j, rec, cash, "treasury-return:r-9")
	full.Lines = []domain.PostingEventLineInput{
		{CorrectsLineID: ptr(cash), DebitAmount: domain.MustAmount("1000")},
		{CorrectsLineID: ptr(rec), CreditAmount: domain.MustAmount("1000")},
	}
	if c := doRequest(r, http.MethodPost, "/v1/postings/events", full, "svc"); c.Code != http.StatusUnprocessableEntity || !strings.Contains(c.Body.String(), "correction_is_exact_reversal") {
		t.Fatalf("exact sent as adjustment: %d %s", c.Code, c.Body.String())
	}
	full.Correction.CorrectionType = domain.CorrectionTypeExactReversal
	c := doRequest(r, http.MethodPost, "/v1/postings/events", full, "svc")
	if c.Code != http.StatusCreated {
		t.Fatalf("exact: %d %s", c.Code, c.Body.String())
	}
	var exec domain.PostingExecution
	_ = json.Unmarshal(c.Body.Bytes(), &exec)
	if s.journals[*exec.JournalID].JournalType != domain.JournalTypeReversal {
		t.Fatal("an exact reversal is a REVERSAL journal")
	}
	// The partial example labelled EXACT_REVERSAL is refused.
	s2 := newStubStore()
	j2, rec2, cash2 := tr05dOriginal(s2)
	partial := tr05dReturn(j2, rec2, cash2, "treasury-return:r-10")
	partial.Correction.CorrectionType = domain.CorrectionTypeExactReversal
	if c := doRequest(newRouter(s2, &stubPublisher{}, &stubAuthZ{}), http.MethodPost, "/v1/postings/events", partial, "svc"); c.Code != http.StatusUnprocessableEntity || !strings.Contains(c.Body.String(), "correction_not_exact_reversal") {
		t.Fatalf("partial as exact: %d %s", c.Code, c.Body.String())
	}
}

func TestTR05d_RefusedCorrections(t *testing.T) {
	type tc struct {
		name   string
		mutate func(*domain.PostAccountingEventRequest, *stubStore, string)
		code   int
		errKey string
	}
	for _, c := range []tc{
		{"no evidence", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) { q.Correction.EvidenceRef = " " }, 400, "invalid_correction"},
		{"no reason", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) { q.Correction.CorrectionReason = "" }, 400, "invalid_correction"},
		{"unknown type", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) {
			q.Correction.CorrectionType = "REVERSAL"
		}, 400, "invalid_correction"},
		{"unknown journal", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) {
			q.Correction.CorrectsJournalID = uuid.NewString()
		}, 404, "journal_not_found"},
		{"not posted", func(_ *domain.PostAccountingEventRequest, s *stubStore, j string) {
			s.journals[j].Status = domain.JournalStatusPending
		}, 409, "correction_original_not_posted"},
		{"reversed", func(_ *domain.PostAccountingEventRequest, s *stubStore, j string) {
			s.journals[j].Status = domain.JournalStatusReversed
		}, 409, "correction_original_not_posted"},
		{"other entity", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) { q.LegalEntityID = "e2" }, 422, "correction_scope_mismatch"},
		{"other currency", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) { q.TransactionCurrency = "EUR" }, 422, "correction_scope_mismatch"},
		{"dated before", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) {
			q.DocumentDate, q.FiscalPeriod = domain.NewDate(2026, 6, 30), "2026-06"
		}, 422, "correction_date_before_original"},
		{"unknown line", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) {
			q.Lines[0].CorrectsLineID = ptr(uuid.NewString())
		}, 422, "invalid_correction_line"},
		{"same side", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) {
			q.Lines[0].DebitAmount, q.Lines[0].CreditAmount = "", domain.MustAmount("390")
		}, 422, "invalid_correction_line"},
		{"unbalanced", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) {
			q.Lines[2].CreditAmount = domain.MustAmount("401")
		}, 422, "invalid_correction_line"},
		{"line with no target", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) { q.Lines[0].CorrectsLineID = nil }, 422, "invalid_correction_line"},
		{"unmapped fee", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) {
			q.Lines[1].MappingKey = ptr("NO_SUCH_MAPPING")
		}, 422, "posting_rule_ambiguous"},
		{"nothing reversed", func(q *domain.PostAccountingEventRequest, _ *stubStore, _ string) {
			q.Lines = []domain.PostingEventLineInput{
				{MappingKey: ptr("TREASURY_TRANSFER_RETURN_FEE"), DebitAmount: domain.MustAmount("10")},
				{MappingKey: ptr("TREASURY_TRANSFER_RETURN_FEE"), CreditAmount: domain.MustAmount("10")},
			}
		}, 422, "invalid_correction_line"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStore()
			j, rec, cash := tr05dOriginal(s)
			q := tr05dReturn(j, rec, cash, "treasury-return:"+c.name)
			c.mutate(&q, s, j)
			res := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodPost, "/v1/postings/events", q, "svc")
			if res.Code != c.code || !strings.Contains(res.Body.String(), c.errKey) {
				t.Fatalf("expected %d %s, got %d %s", c.code, c.errKey, res.Code, res.Body.String())
			}
			if len(s.corrections) != 0 || len(s.postingExecutions) != 0 {
				t.Fatal("a refused correction records nothing")
			}
		})
	}
	// corrects_line_id without a correction is refused, not ignored.
	s := newStubStore()
	q := validPostEventReq()
	q.Lines[0].CorrectsLineID = ptr(uuid.NewString())
	if res := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodPost, "/v1/postings/events", q, "svc"); res.Code != http.StatusBadRequest {
		t.Fatalf("corrects_line_id without correction: %d", res.Code)
	}
}

// The posting transaction fails (a concurrent correction took the residual, or the store is down): the execution is
// recorded FAILED and can be reprocessed; the reprocess posts the correction once it passes again.
func TestTR05d_FailedTransactionIsReprocessed(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	j, rec, cash := tr05dOriginal(s)
	s.correctionErr = errors.New("connection reset")
	res := doRequest(r, http.MethodPost, "/v1/postings/events", tr05dReturn(j, rec, cash, "treasury-return:r-5"), "svc")
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d %s", res.Code, res.Body.String())
	}
	execID := s.bySourceEvent[testTenantID+"|treasury-return:r-5"]
	if e := s.postingExecutions[execID]; e == nil || e.Status != domain.PostingExecutionStatusFailed {
		t.Fatalf("execution: %+v", e)
	}
	s.correctionErr = nil
	rp := doRequest(r, http.MethodPost, "/v1/postings/"+execID+"/reprocess", nil, "ops")
	if rp.Code != http.StatusOK || len(s.corrections) != 1 {
		t.Fatalf("reprocess: %d %s", rp.Code, rp.Body.String())
	}
	if e := s.postingExecutions[execID]; e.Status != domain.PostingExecutionStatusCommitted || e.JournalID == nil {
		t.Fatalf("execution after reprocess: %+v", e)
	}
}

func TestTR05d_ReadNeedsPermission(t *testing.T) {
	s := newStubStore()
	j, _, _ := tr05dOriginal(s)
	res := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{err: domain.ErrAuthorizationDenied}), http.MethodGet, "/v1/journals/"+j+"/corrections", nil, "x")
	if res.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", res.Code)
	}
	if res := doRequest(newRouter(s, &stubPublisher{}, &stubAuthZ{}), http.MethodGet, "/v1/journals/"+uuid.NewString()+"/corrections", nil, "x"); res.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", res.Code)
	}
}
