package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

type fakeExt struct{ completion int }

func (f *fakeExt) RecordEvidence(context.Context, string, domain.RecordEvidenceRequest) (*domain.ObligationEvidence, error) {
	return &domain.ObligationEvidence{EvidenceID: "oev-1"}, nil
}
func (f *fakeExt) GetEvidence(context.Context, string) (*domain.EvidenceSummary, error) {
	return &domain.EvidenceSummary{}, nil
}
func (f *fakeExt) CountEvidence(context.Context, string, domain.EvidenceKind) (int, error) {
	return f.completion, nil
}
func (f *fakeExt) GetDueSchedule(context.Context, string, int, time.Time) (*domain.DueSchedule, error) {
	return &domain.DueSchedule{}, nil
}
func (f *fakeExt) GetOverdueCritical(context.Context, string, time.Time) ([]domain.Obligation, error) {
	return nil, nil
}
func (f *fakeExt) GetContractObligationMap(context.Context, string) (*domain.ContractObligationMap, error) {
	return &domain.ContractObligationMap{}, nil
}
func (f *fakeExt) MarkDueSweep(context.Context, time.Time, int) (int, error) { return 0, nil }

type fakeContracts string

func (f fakeContracts) Check(context.Context, string, string, string) string { return string(f) }

func extRouter(h *Handler) chi.Router {
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	return r
}

func seedActive(h *Handler, id string) {
	st := h.store.(*stubStore)
	st.obligations[id] = &domain.Obligation{ObligationID: id, LegalEntityID: "le-1", SourceType: "CONTRACT", SourceID: "ctr-1",
		Status: domain.ObligationStatusPlanned}
}

func TestExtRoutes_CoexistWithMountedSubrouter(t *testing.T) {
	h := newTestHandler().WithExt(&fakeExt{})
	r := extRouter(h)
	for _, p := range []string{"/v1/obligations/due-schedule", "/v1/obligations/overdue-critical", "/v1/obligations/by-contract/c1", "/v1/obligations/x/evidence"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, as(buildRequest(http.MethodGet, p, nil), "p1"))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, w.Code)
		}
	}
}

func TestSchedule_RefusesWhenSourceContractNotExecuted(t *testing.T) {
	h := newTestHandler().WithContracts(fakeContracts("NOT_EXECUTED"))
	seedActive(h, "o1")
	w := httptest.NewRecorder()
	extRouter(h).ServeHTTP(w, as(buildRequest(http.MethodPost, "/v1/obligations/o1/schedule",
		domain.ScheduleObligationRequest{TriggerDescription: "t", CalculationMethod: "c"}), "p1"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422 — %s", w.Code, w.Body.String())
	}
}

func TestSchedule_NotCheckedDoesNotBlock(t *testing.T) {
	h := newTestHandler().WithContracts(fakeContracts("NOT_CHECKED"))
	seedActive(h, "o1")
	w := httptest.NewRecorder()
	extRouter(h).ServeHTTP(w, as(buildRequest(http.MethodPost, "/v1/obligations/o1/schedule",
		domain.ScheduleObligationRequest{TriggerDescription: "t", CalculationMethod: "c"}), "p1"))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 — %s", w.Code, w.Body.String())
	}
}

func TestComplete_RequiresEvidenceWhenToggledOn(t *testing.T) {
	ext := &fakeExt{}
	h := newTestHandler().WithExt(ext).WithRequireEvidence(true)
	seedActive(h, "o1")
	r := extRouter(h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, as(buildRequest(http.MethodPost, "/v1/obligations/o1/complete", nil), "p1"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("without evidence: %d, want 422", w.Code)
	}
	ext.completion = 1
	w = httptest.NewRecorder()
	r.ServeHTTP(w, as(buildRequest(http.MethodPost, "/v1/obligations/o1/complete", nil), "p1"))
	if w.Code == http.StatusUnprocessableEntity {
		t.Fatalf("with evidence still refused: %s", w.Body.String())
	}
}

func TestRecordEvidence_ValidatesAndAuthorizes(t *testing.T) {
	h := newTestHandler().WithExt(&fakeExt{})
	seedActive(h, "o1")
	r := extRouter(h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, as(buildRequest(http.MethodPost, "/v1/obligations/o1/evidence", domain.RecordEvidenceRequest{Kind: "COMPLETION"}), "p1"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("no reference: %d, want 400", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, as(buildRequest(http.MethodPost, "/v1/obligations/o1/evidence", domain.RecordEvidenceRequest{Kind: "COMPLETION", Reference: "v://1"}), "p1"))
	if w.Code != http.StatusCreated {
		t.Fatalf("valid: %d, want 201 — %s", w.Code, w.Body.String())
	}
	h2 := newTestHandler().WithExt(&fakeExt{})
	h2.authz = &stubAuthzClient{deny: true}
	seedActive(h2, "o1")
	w = httptest.NewRecorder()
	extRouter(h2).ServeHTTP(w, as(buildRequest(http.MethodPost, "/v1/obligations/o1/evidence", domain.RecordEvidenceRequest{Kind: "COMPLETION", Reference: "v://1"}), "p1"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("denied: %d, want 403", w.Code)
	}
}
