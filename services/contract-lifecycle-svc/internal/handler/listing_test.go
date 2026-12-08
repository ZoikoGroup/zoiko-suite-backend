package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

func listWith(t *testing.T, query string) (*httptest.ResponseRecorder, *stubStore) {
	t.Helper()
	h := newTestHandler()
	st := h.store.(*stubStore)
	w := httptest.NewRecorder()
	h.ListContracts(w, buildRequest(http.MethodGet, "/v1/contracts?"+query, nil))
	return w, st
}

func TestListContracts_ParsesFilters(t *testing.T) {
	w, st := listWith(t, "legal_entity_id=le-1&status=review,Approved&signature_status=sent&contract_type=msa&q=acme&renewal_within_days=90&has_open_deviations=true&limit=10&offset=20")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	f := st.lastFilter
	if f.LegalEntityID != "le-1" || f.Query != "acme" || f.ContractType != domain.ContractTypeMSA {
		t.Errorf("unexpected scalar filters: %+v", f)
	}
	if len(f.Statuses) != 2 || f.Statuses[0] != domain.ContractStatusReview || f.Statuses[1] != domain.ContractStatusApproved {
		t.Errorf("statuses not parsed: %+v", f.Statuses)
	}
	if len(f.SignatureStatus) != 1 || f.SignatureStatus[0] != domain.SignatureStatusSent {
		t.Errorf("signature status not parsed: %+v", f.SignatureStatus)
	}
	if f.RenewalWithinDays != 90 || !f.HasOpenDeviations || f.Limit != 10 || f.Offset != 20 {
		t.Errorf("unexpected numeric filters: %+v", f)
	}
}

func TestListContracts_RejectsBadValues(t *testing.T) {
	for _, q := range []string{
		"status=BOGUS", "signature_status=NOPE", "contract_type=X",
		"limit=abc", "limit=-1", "offset=-5", "renewal_within_days=x", "has_open_deviations=maybe",
	} {
		w, _ := listWith(t, q)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", q, w.Code)
		}
	}
}

func TestListContracts_PageEnvelope(t *testing.T) {
	w, _ := listWith(t, "limit=9999")
	var body struct {
		Contracts []domain.Contract `json:"contracts"`
		Total     int               `json:"total"`
		Limit     int               `json:"limit"`
		Offset    int               `json:"offset"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Limit != domain.MaxListLimit {
		t.Errorf("limit should clamp to %d, got %d", domain.MaxListLimit, body.Limit)
	}
	if body.Contracts == nil {
		t.Error("contracts must be [] not null")
	}
}

func TestContractSummary(t *testing.T) {
	h := newTestHandler()
	w := httptest.NewRecorder()
	h.ContractSummary(w, buildRequest(http.MethodGet, "/v1/contracts/summary?renewal_window_days=30", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var s domain.ContractSummary
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if s.RenewalWindowDays != 30 {
		t.Errorf("window not passed through: %d", s.RenewalWindowDays)
	}

	w = httptest.NewRecorder()
	h.ContractSummary(w, buildRequest(http.MethodGet, "/v1/contracts/summary?renewal_window_days=-1", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for negative window, got %d", w.Code)
	}
}
