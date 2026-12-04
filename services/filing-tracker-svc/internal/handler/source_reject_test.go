package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/domain"
)

func send(t *testing.T, r http.Handler, method, path, principal string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", "tenant-1")
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func routerWith(h *Handler) *chi.Mux {
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	return r
}

func payrollFiling(runID string) map[string]any {
	return map[string]any{
		"legal_entity_id": "entity-1", "jurisdiction_id": "GB", "filing_authority": "DEMO-AUTHORITY",
		"filing_type": "DEMO_PAYROLL_RETURN", "period_key": "2026-11", "due_date": "2026-12-19",
		"source_type": "PAYROLL_RUN", "source_ref": runID,
	}
}

func TestCreate_SourceIsAllOrNothingAndNeedsAFilingType(t *testing.T) {
	st := newMockStore()
	r := routerWith(New(st, &mockAuthz{}, zap.NewNop()))

	half := payrollFiling("run-1")
	delete(half, "source_ref")
	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "p-1", half); w.Code != http.StatusBadRequest {
		t.Fatalf("source_type without source_ref: got %d, want 400", w.Code)
	}

	noType := payrollFiling("run-1")
	delete(noType, "filing_type")
	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "p-1", noType); w.Code != http.StatusBadRequest {
		t.Fatalf("linked filing without filing_type: got %d, want 400 (no silent VAT default)", w.Code)
	}

	badDate := payrollFiling("run-1")
	badDate["due_date"] = "19/12/2026"
	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "p-1", badDate); w.Code != http.StatusBadRequest {
		t.Fatalf("bad due_date: got %d, want 400", w.Code)
	}

	w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "p-1", payrollFiling("run-1"))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: got %d %s", w.Code, w.Body)
	}
	var got domain.FilingRequirement
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.SourceType == nil || *got.SourceType != domain.SourceTypePayrollRun || got.SourceRef == nil || *got.SourceRef != "run-1" {
		t.Fatalf("source not stored: %+v", got)
	}
}

func TestCreate_ConfiguredFilingTypesRefuseOthers(t *testing.T) {
	st := newMockStore()
	r := routerWith(New(st, &mockAuthz{}, zap.NewNop()).WithFilingTypes([]string{"DEMO_PAYROLL_RETURN"}))

	other := payrollFiling("run-1")
	other["filing_type"] = "SOMETHING_ELSE"
	w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "p-1", other)
	if w.Code != http.StatusUnprocessableEntity || !bytes.Contains(w.Body.Bytes(), []byte(codeFilingTypeUnknown)) {
		t.Fatalf("unconfigured type: got %d %s, want 422 %s", w.Code, w.Body, codeFilingTypeUnknown)
	}
	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "p-1", payrollFiling("run-1")); w.Code != http.StatusCreated {
		t.Fatalf("configured type: got %d %s", w.Code, w.Body)
	}
}

func TestList_FiltersBySource(t *testing.T) {
	st := newMockStore()
	h := New(st, &mockAuthz{}, zap.NewNop())
	r := routerWith(h)
	a, b := payrollFiling("run-a"), payrollFiling("run-b")
	b["period_key"] = "2026-10"
	for i, body := range []map[string]any{a, b} {
		w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "p-1", body)
		if w.Code != http.StatusCreated {
			t.Fatalf("create %d: %d", i, w.Code)
		}
		// the mock assigns a fixed id; re-key so both are kept
		f := st.items["ftrk-test-202"]
		delete(st.items, "ftrk-test-202")
		f.FilingID = "f-" + *f.SourceRef
		st.items[f.FilingID] = f
	}
	w := send(t, r, http.MethodGet, "/v1/filing-tracker/requirements?legal_entity_id=entity-1&source_type=PAYROLL_RUN&source_ref=run-b", "p-1", nil)
	var out struct {
		Items []domain.FilingRequirement `json:"filing_requirements"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Items) != 1 || out.Items[0].FilingID != "f-run-b" {
		t.Fatalf("source filter: got %+v", out.Items)
	}
}

func TestReject_OnlyASubmittedFilingAndNotBySubmitter(t *testing.T) {
	st := newMockStore()
	r := routerWith(New(st, &mockAuthz{}, zap.NewNop()))
	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "maker", payrollFiling("run-1")); w.Code != http.StatusCreated {
		t.Fatalf("create: %d", w.Code)
	}
	id := "ftrk-test-202"
	reject := map[string]any{"rejection_reason": "authority: employer reference mismatch", "evidence_ref": "doc://rejection-1"}

	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements/"+id+"/reject", "checker", reject); w.Code != http.StatusConflict {
		t.Fatalf("reject before submit: got %d, want 409", w.Code)
	}
	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements/"+id+"/submit", "maker", map[string]any{"submission_reference": "SUB-1", "evidence_ref": "doc://receipt-1"}); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements/"+id+"/reject", "checker", map[string]any{"rejection_reason": "  "}); w.Code != http.StatusBadRequest {
		t.Fatalf("blank reason: got %d, want 400", w.Code)
	}
	w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements/"+id+"/reject", "maker", reject)
	if w.Code != http.StatusForbidden || !bytes.Contains(w.Body.Bytes(), []byte(codeSegregationOfDuties)) {
		t.Fatalf("submitter rejecting: got %d %s, want 403 %s", w.Code, w.Body, codeSegregationOfDuties)
	}
	w = send(t, r, http.MethodPost, "/v1/filing-tracker/requirements/"+id+"/reject", "checker", reject)
	if w.Code != http.StatusOK {
		t.Fatalf("reject: %d %s", w.Code, w.Body)
	}
	var got domain.FilingRequirement
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.Status != domain.StatusRejected || got.RejectedBy == nil || *got.RejectedBy != "checker" {
		t.Fatalf("rejection not recorded: %+v", got)
	}
}

func TestOverdueIsDerivedAndNeverOnASentFiling(t *testing.T) {
	st := newMockStore()
	h := New(st, &mockAuthz{}, zap.NewNop())
	h.today = func() string { return "2027-01-05" }
	r := routerWith(h)
	if w := send(t, r, http.MethodPost, "/v1/filing-tracker/requirements", "maker", payrollFiling("run-1")); w.Code != http.StatusCreated {
		t.Fatalf("create: %d", w.Code)
	}
	id := "ftrk-test-202"
	var got domain.FilingRequirement
	w := send(t, r, http.MethodGet, "/v1/filing-tracker/requirements/"+id, "maker", nil)
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if !got.Overdue || got.Status != domain.StatusScheduled {
		t.Fatalf("past due and unsent: want overdue flag with status unchanged, got %+v", got)
	}
	send(t, r, http.MethodPost, "/v1/filing-tracker/requirements/"+id+"/submit", "maker", map[string]any{"submission_reference": "SUB-1"})
	w = send(t, r, http.MethodGet, "/v1/filing-tracker/requirements/"+id, "maker", nil)
	got = domain.FilingRequirement{}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.Overdue || got.Status != domain.StatusSubmitted {
		t.Fatalf("sent filing (awaiting authority): want not overdue and SUBMITTED, got %+v", got)
	}
}
