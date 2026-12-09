package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

func TestListCommercial_DefaultsToExecutedAndEffective(t *testing.T) {
	h := newTestHandler()
	st := h.store.(*stubStore)
	w := httptest.NewRecorder()
	h.ListCommercial(w, buildRequest(http.MethodGet, "/v1/contracts/commercial", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	got := st.lastFilter.Statuses
	if len(got) != 2 || got[0] != domain.ContractStatusExecuted || got[1] != domain.ContractStatusEffective {
		t.Fatalf("expected EXECUTED and EFFECTIVE by default, got %v", got)
	}
}

func TestListCommercial_ExplicitStatusWins(t *testing.T) {
	h := newTestHandler()
	st := h.store.(*stubStore)
	w := httptest.NewRecorder()
	h.ListCommercial(w, buildRequest(http.MethodGet, "/v1/contracts/commercial?status=expired", nil))
	if w.Code != http.StatusOK || len(st.lastFilter.Statuses) != 1 || st.lastFilter.Statuses[0] != domain.ContractStatusExpired {
		t.Fatalf("an explicit status must override the default, got %d %v", w.Code, st.lastFilter.Statuses)
	}
}

func TestListCommercial_RowsCarryRenewalAndEnvelope(t *testing.T) {
	h := newTestHandler()
	st := h.store.(*stubStore)
	end := "2030-01-01"
	st.contracts["c1"] = &domain.Contract{ContractID: "c1", Status: domain.ContractStatusEffective, EffectiveTo: &end}
	w := httptest.NewRecorder()
	h.ListCommercial(w, buildRequest(http.MethodGet, "/v1/contracts/commercial?limit=9999", nil))
	var body struct {
		Items []domain.CommercialRow `json:"items"`
		Total int                    `json:"total"`
		Limit int                    `json:"limit"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Items) != 1 || body.Items[0].Renewal.State != domain.RenewalUpcoming || body.Items[0].Renewal.EndDate == nil {
		t.Fatalf("expected one row with a computed renewal position, got %+v", body.Items)
	}
	if body.Limit != domain.MaxListLimit {
		t.Fatalf("limit must be clamped to %d, got %d", domain.MaxListLimit, body.Limit)
	}
}

func TestListCommercial_RejectsBadFilter(t *testing.T) {
	h := newTestHandler()
	w := httptest.NewRecorder()
	h.ListCommercial(w, buildRequest(http.MethodGet, "/v1/contracts/commercial?status=BOGUS", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}
