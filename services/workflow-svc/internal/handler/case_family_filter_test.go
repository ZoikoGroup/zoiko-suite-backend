package handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/workflow-svc/internal/domain"
)

// GET /v1/cases?case_family=... narrows the list to one family. Before this the
// store's CaseFamily filter existed but the handler never set it and the query
// never applied it, so a caller asking for PAYROLL_HR got every family.

func listCases(t *testing.T, store *stubStore, query string) *httptest.ResponseRecorder {
	t.Helper()
	r := newTestRouter(store)
	req := scopedAs(httptest.NewRequest(http.MethodGet, "/v1/cases"+query, nil), "hr-officer-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestListCases_CaseFamilyFilterIsPassedToTheStore(t *testing.T) {
	store := &stubStore{}
	w := listCases(t, store, "?case_family=PAYROLL_HR")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if store.lastCaseFilter.CaseFamily != domain.CaseFamilyPayrollHR {
		t.Errorf("expected the store to be asked for PAYROLL_HR, got %q", store.lastCaseFilter.CaseFamily)
	}
}

func TestListCases_CaseFamilyIsCaseInsensitive(t *testing.T) {
	store := &stubStore{}
	w := listCases(t, store, "?case_family=payroll_hr")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if store.lastCaseFilter.CaseFamily != domain.CaseFamilyPayrollHR {
		t.Errorf("expected PAYROLL_HR, got %q", store.lastCaseFilter.CaseFamily)
	}
}

func TestListCases_UnknownCaseFamilyIsRefusedNotIgnored(t *testing.T) {
	store := &stubStore{}
	w := listCases(t, store, "?case_family=NOT_A_FAMILY")

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}
	if store.listCasesCalls != 0 {
		t.Errorf("an unknown family must not reach the store, but ListCases was called %d time(s)", store.listCasesCalls)
	}
}

func TestListCases_NoCaseFamilyLeavesTheFilterOpen(t *testing.T) {
	store := &stubStore{}
	w := listCases(t, store, "")

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if store.lastCaseFilter.CaseFamily != "" {
		t.Errorf("expected no family filter, got %q", store.lastCaseFilter.CaseFamily)
	}
}
