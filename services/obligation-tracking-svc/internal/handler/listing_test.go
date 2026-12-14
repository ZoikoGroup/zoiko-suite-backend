package handler

import (
	"encoding/json"
	"github.com/go-chi/chi/v5"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

func listWith(t *testing.T, path string) (*httptest.ResponseRecorder, *stubStore) {
	t.Helper()
	h := newTestHandler()
	st := h.store.(*stubStore)
	w := httptest.NewRecorder()
	newRouter(h).ServeHTTP(w, buildRequest(http.MethodGet, path, nil))
	return w, st
}

func TestListObligations_ParsesFilters(t *testing.T) {
	w, st := listWith(t, "/v1/obligations?legal_entity_id=le-1&status=due,Planned&source_type=contract&source_id=ctr-9&risk_level=high&due_before=2026-12-31&due_after=2026-01-01&overdue=true&open=true&limit=10&offset=5")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	f := st.lastFilter
	if f.SourceID != "ctr-9" || f.SourceType != "CONTRACT" || f.RiskLevel != domain.RiskLevelHigh || f.LegalEntityID != "le-1" {
		t.Errorf("scalars: %+v", f)
	}
	if len(f.Statuses) != 2 || f.Statuses[0] != domain.ObligationStatusDue || f.Statuses[1] != domain.ObligationStatusPlanned {
		t.Errorf("statuses: %+v", f.Statuses)
	}
	if f.DueBefore != "2026-12-31" || f.DueAfter != "2026-01-01" || !f.Overdue || !f.OpenOnly || f.Limit != 10 || f.Offset != 5 {
		t.Errorf("others: %+v", f)
	}
}

func TestListObligations_RejectsBadValues(t *testing.T) {
	for _, q := range []string{
		"status=BOGUS", "source_type=REGULATION", "risk_level=EXTREME", "due_before=31-12-2026",
		"due_after=tomorrow", "overdue=maybe", "open=2", "limit=x", "limit=-1", "offset=-1",
	} {
		w, _ := listWith(t, "/v1/obligations?"+q)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", q, w.Code)
		}
	}
}

func TestListObligations_Envelope(t *testing.T) {
	w, _ := listWith(t, "/v1/obligations?limit=9999")
	var body struct {
		Obligations []domain.Obligation `json:"obligations"`
		Total       int                 `json:"total"`
		Limit       int                 `json:"limit"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Limit != domain.MaxListLimit || body.Obligations == nil {
		t.Errorf("limit=%d obligations nil=%v", body.Limit, body.Obligations == nil)
	}
}

func TestSummaryAndRollupRoutes(t *testing.T) {
	w, st := listWith(t, "/v1/obligations/summary?source_id=ctr-1&due_window_days=14")
	if w.Code != http.StatusOK || st.lastSource != "ctr-1" {
		t.Fatalf("summary: %d %s (source=%q)", w.Code, w.Body.String(), st.lastSource)
	}
	var sum domain.ObligationSummary
	_ = json.Unmarshal(w.Body.Bytes(), &sum)
	if sum.DueWindowDays != 14 {
		t.Errorf("window not passed: %d", sum.DueWindowDays)
	}
	if w, _ := listWith(t, "/v1/obligations/summary?due_window_days=-3"); w.Code != http.StatusBadRequest {
		t.Errorf("negative window: %d", w.Code)
	}
	if w, _ := listWith(t, "/v1/obligations/rollup?source_type=CONTRACT"); w.Code != http.StatusOK {
		t.Errorf("rollup: %d", w.Code)
	}
	if w, _ := listWith(t, "/v1/obligations/rollup?source_type=NOPE"); w.Code != http.StatusBadRequest {
		t.Errorf("rollup bad type: %d", w.Code)
	}
}

func newRouter(h *Handler) http.Handler {
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	return r
}
