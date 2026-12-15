package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

type stubObligations struct {
	rollups map[string]domain.ObligationRollup
	err     error
	asked   []string
}

func (s *stubObligations) Rollup(_ context.Context, _, _ string, ids []string) (map[string]domain.ObligationRollup, error) {
	s.asked = ids
	return s.rollups, s.err
}

func commercialRows(t *testing.T, h *Handler) []domain.CommercialRow {
	t.Helper()
	w := httptest.NewRecorder()
	h.ListCommercial(w, buildRequest(http.MethodGet, "/v1/contracts/commercial", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Items []domain.CommercialRow `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Items
}

func seedTwo(h *Handler) {
	st := h.store.(*stubStore)
	st.contracts["c1"] = &domain.Contract{ContractID: "c1", Status: domain.ContractStatusEffective}
	st.contracts["c2"] = &domain.Contract{ContractID: "c2", Status: domain.ContractStatusExecuted}
}

func TestCommercial_DeliveryComesFromObligations(t *testing.T) {
	h := newTestHandler()
	seedTwo(h)
	ob := &stubObligations{rollups: map[string]domain.ObligationRollup{"c1": {Total: 2, Open: 2, Overdue: 1}}}
	h.WithObligations(ob)
	byID := map[string]domain.DeliveryState{}
	for _, row := range commercialRows(t, h) {
		byID[row.Contract.ContractID] = row.Delivery.State
	}
	if byID["c1"] != domain.DeliveryException || byID["c2"] != domain.DeliveryNoCommitments {
		t.Fatalf("expected c1 EXCEPTION and c2 NO_COMMITMENTS, got %v", byID)
	}
	if len(ob.asked) != 2 {
		t.Fatalf("the whole page must be read in one call, got ids %v", ob.asked)
	}
}

func TestCommercial_UnreadableObligationsAreUnavailableNotOnTrack(t *testing.T) {
	h := newTestHandler()
	seedTwo(h)
	h.WithObligations(&stubObligations{err: errors.New("down")})
	for _, row := range commercialRows(t, h) {
		if row.Delivery.State != domain.DeliveryUnavailable || row.Delivery.Detail == "" {
			t.Fatalf("expected UNAVAILABLE with a reason, got %+v", row.Delivery)
		}
	}
}

func TestCommercial_NoObligationReaderConfigured(t *testing.T) {
	h := newTestHandler()
	seedTwo(h)
	for _, row := range commercialRows(t, h) {
		if row.Delivery.State != domain.DeliveryUnavailable {
			t.Fatalf("expected UNAVAILABLE when no reader is configured, got %s", row.Delivery.State)
		}
	}
}
