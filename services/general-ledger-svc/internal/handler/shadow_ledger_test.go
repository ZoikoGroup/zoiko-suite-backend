package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/shadowledger"
)

// The stub keeps the store's rules: only a VALIDATED dataset is compared, and a repeat of the same dataset, extract,
// lines and tolerance returns the report already made. The comparison itself is the real shadowledger.Compare.
func (s *stubStore) CreateShadowEquivalenceReport(_ context.Context, tenantID string, req shadowledger.Request, tolerance, principalID string) (*shadowledger.Report, bool, error) {
	tb, ok := s.trialBalances[req.TrialBalanceSnapshotID]
	if !ok || tb.TenantID != tenantID {
		return nil, false, domain.ErrTrialBalanceNotFound
	}
	lh := shadowledger.LinesHash(req.Lines)
	for _, r := range s.shadowReports {
		if r.TrialBalanceSnapshotID == tb.TrialBalanceSnapshotID && r.SourceExtractHash == req.SourceExtractHash && r.LinesHash == lh && r.Tolerance == tolerance {
			if r.SourceSystem != req.SourceSystem || r.SourceExtractRef != req.SourceExtractRef {
				return nil, false, domain.ErrShadowReportConflict
			}
			return r, false, nil
		}
	}
	if tb.Status != domain.TrialBalanceValidated {
		return nil, false, domain.ErrShadowTrialBalanceNotValidated
	}
	zoiko := []shadowledger.ZoikoLine{}
	for _, l := range tb.Lines {
		zoiko = append(zoiko, shadowledger.ZoikoLine{AccountCode: l.AccountCode, NetBalance: l.NetBalance})
	}
	tol, _ := shadowledger.ParseAmount(tolerance)
	res := shadowledger.Compare(req.Lines, zoiko, tol)
	r := &shadowledger.Report{ReportID: "rep-" + req.SourceExtractHash[:8], LegalEntityID: tb.LegalEntityID, FiscalPeriod: tb.FiscalPeriod,
		TrialBalanceSnapshotID: tb.TrialBalanceSnapshotID, SourceSystem: req.SourceSystem, SourceExtractRef: req.SourceExtractRef, SourceExtractHash: req.SourceExtractHash, LinesHash: lh, Tolerance: tolerance,
		CreatedBy: principalID, Result: res}
	if s.shadowReports == nil {
		s.shadowReports = map[string]*shadowledger.Report{}
	}
	s.shadowReports[r.ReportID] = r
	return r, true, nil
}

func (s *stubStore) GetShadowEquivalenceReport(_ context.Context, _, id string) (*shadowledger.Report, error) {
	if r, ok := s.shadowReports[id]; ok {
		return r, nil
	}
	return nil, domain.ErrShadowReportNotFound
}

// The stub returns a summary that no page could produce, so the test sees the handler passes the store's summary
// through instead of summarising the page it got.
func (s *stubStore) ListShadowEquivalenceReports(_ context.Context, _, entity, _ string, _ int) ([]shadowledger.Report, shadowledger.Summary, error) {
	out := []shadowledger.Report{}
	for _, r := range s.shadowReports {
		if r.LegalEntityID == entity {
			out = append(out, *r)
		}
	}
	return out, shadowledger.NewSummary(7, 3), nil
}

func TestShadowLedgerRoutes(t *testing.T) {
	s := newStubStore()
	a := &stubAuthZ{}
	r := newRouter(s, &stubPublisher{}, a)
	createFinalizedJournal(t, r, validCreateReq())
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/trial-balance/compile", domain.CompileTrialBalanceRequest{LegalEntityID: "e1", FiscalPeriod: "2026-07"}, "principal-1", "tb-key-1")
	var tb domain.TrialBalanceSnapshot
	_ = json.Unmarshal(rec.Body.Bytes(), &tb)

	extract := func(hash string, amount string) shadowledger.Request {
		return shadowledger.Request{TrialBalanceSnapshotID: tb.TrialBalanceSnapshotID, SourceSystem: "LegacyERP", SourceExtractRef: "tb.csv",
			SourceExtractHash: strings.Repeat(hash, 64), Lines: []shadowledger.LegacyLine{
				{LegacyAccount: "CASH", AccountCode: "1000", NetBalance: amount},
				{LegacyAccount: "SALES", AccountCode: "4000", NetBalance: "-" + amount},
			}}
	}
	post := func(req any) *httpResult {
		rec := doRequest(r, http.MethodPost, "/v1/shadow-ledger/equivalence-reports/", req, "analyst-1")
		return &httpResult{rec.Code, rec.Body.String()}
	}

	// the extract is checked before anything else
	bad := extract("a", "100.00")
	bad.Lines[1].NetBalance = "-99.00"
	if res := post(bad); res.code != http.StatusUnprocessableEntity || !strings.Contains(res.body, "invalid_legacy_extract") || !strings.Contains(res.body, "does not balance") {
		t.Fatalf("unbalanced legacy extract: %+v", res)
	}
	noHash := extract("a", "100.00")
	noHash.SourceExtractHash = "abc"
	if res := post(noHash); res.code != http.StatusUnprocessableEntity {
		t.Fatalf("extract hash required: %+v", res)
	}

	// only a validated dataset is compared
	if res := post(extract("a", "100.00")); res.code != http.StatusUnprocessableEntity || !strings.Contains(res.body, "trial_balance_not_validated") {
		t.Fatalf("unvalidated: %+v", res)
	}
	s.trialBalances[tb.TrialBalanceSnapshotID].Status = domain.TrialBalanceValidated

	res := post(extract("a", "100.00"))
	if res.code != http.StatusCreated || !strings.Contains(res.body, `"verdict":"EQUIVALENT"`) {
		t.Fatalf("equivalent: %+v", res)
	}
	if a.actions[len(a.actions)-1] != "GL_SHADOW_LEDGER_COMPARE" {
		t.Fatalf("comparing needs its own action: %v", a.actions)
	}
	if again := post(extract("a", "100.00")); again.code != http.StatusOK {
		t.Fatalf("a retry returns the report already made: %+v", again)
	}
	// the same figures named as another extract are not that report (SL-01)
	relabelled := extract("a", "100.00")
	relabelled.SourceExtractRef = "other.csv"
	if res := post(relabelled); res.code != http.StatusConflict || !strings.Contains(res.body, "shadow_report_conflict") {
		t.Fatalf("relabelled replay: %+v", res)
	}
	// an identifier that would make the hashes ambiguous, or that a report row cannot hold, is refused up front
	for name, mutate := range map[string]func(*shadowledger.Request){
		"pipe":     func(q *shadowledger.Request) { q.Lines[0].LegacyAccount = "CA|SH" },
		"comma":    func(q *shadowledger.Request) { q.Lines[1].AccountCode = "40,00" },
		"newline":  func(q *shadowledger.Request) { q.Lines[0].LegacyAccount = "CA\nSH" },
		"too long": func(q *shadowledger.Request) { q.Lines[0].AccountCode = strings.Repeat("9", 65) },
	} {
		q := extract("e", "100.00")
		mutate(&q)
		if res := post(q); res.code != http.StatusUnprocessableEntity || !strings.Contains(res.body, "invalid_legacy_extract") {
			t.Fatalf("%s: %+v", name, res)
		}
	}
	if ne := post(extract("b", "90.00")); ne.code != http.StatusCreated || !strings.Contains(ne.body, `"verdict":"NOT_EQUIVALENT"`) {
		t.Fatalf("not equivalent: %+v", ne)
	}

	list := doRequest(r, http.MethodGet, "/v1/shadow-ledger/equivalence-reports/?legal_entity_id=e1", nil, "auditor-1")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"summary":{"scopes":7,"equivalent_count":3,"success_rate":"0.4286"}`) || a.actions[len(a.actions)-1] != "GL_SHADOW_LEDGER_READ" {
		t.Fatalf("list: %d %s", list.Code, list.Body.String())
	}
	if rec := doRequest(r, http.MethodGet, "/v1/shadow-ledger/equivalence-reports/", nil, "auditor-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("the listing is scoped to an entity: %d", rec.Code)
	}
	if rec := doRequest(r, http.MethodGet, "/v1/shadow-ledger/equivalence-reports/rep-aaaaaaaa", nil, "auditor-1"); rec.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(r, http.MethodGet, "/v1/shadow-ledger/equivalence-reports/nope", nil, "auditor-1"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown report: %d", rec.Code)
	}

	// reading does not imply comparing
	a.err, a.denyAction = domain.ErrAuthorizationDenied, "GL_SHADOW_LEDGER_COMPARE"
	if res := post(extract("c", "100.00")); res.code != http.StatusForbidden {
		t.Fatalf("compare without the grant: %+v", res)
	}
}

type httpResult struct {
	code int
	body string
}
