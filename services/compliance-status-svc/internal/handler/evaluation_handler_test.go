package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/compliance-status-svc/internal/domain"
	"zoiko.io/compliance-status-svc/internal/store"
)

// evalStore is mockStore plus an in-memory evaluation half.
type evalStore struct {
	*mockStore
	evals map[string]*domain.ComplianceHealth
	gaps  map[string]*domain.ComplianceGap
}

func newEvalStore() *evalStore {
	return &evalStore{mockStore: newMockStore(), evals: map[string]*domain.ComplianceHealth{}, gaps: map[string]*domain.ComplianceGap{}}
}

func (s *evalStore) Evaluate(_ context.Context, c *domain.ComplianceHealth, _ store.EventMeta) error {
	c.StatusID = "cstat-1"
	c.CalculateHealthScore()
	s.evals[c.StatusID] = c
	return nil
}

func (s *evalStore) GetEvaluationByID(_ context.Context, id string) (*domain.ComplianceHealth, error) {
	if c, ok := s.evals[id]; ok {
		return c, nil
	}
	return nil, domain.ErrStatusRecordNotFound
}

func (s *evalStore) ListEvaluations(context.Context, string, string, string, string) ([]domain.ComplianceHealth, error) {
	var out []domain.ComplianceHealth
	for _, c := range s.evals {
		out = append(out, *c)
	}
	return out, nil
}

func (s *evalStore) CreateGap(_ context.Context, g *domain.ComplianceGap, meta store.EventMeta) error {
	g.GapID = "cgap-1"
	g.Status = domain.GapOpen
	creator := meta.ActorID
	g.CreatedBy = &creator
	s.gaps[g.GapID] = g
	return nil
}

func (s *evalStore) ListGaps(context.Context, string, string, string, string) ([]domain.ComplianceGap, error) {
	var out []domain.ComplianceGap
	for _, g := range s.gaps {
		out = append(out, *g)
	}
	return out, nil
}

func (s *evalStore) GetGapByID(_ context.Context, id string) (*domain.ComplianceGap, error) {
	if g, ok := s.gaps[id]; ok {
		return g, nil
	}
	return nil, domain.ErrGapNotFound
}

func (s *evalStore) ResolveGap(_ context.Context, id string, _ *domain.ResolveGapRequest, meta store.EventMeta) (*domain.ComplianceGap, error) {
	g := s.gaps[id]
	if g.Status == domain.GapResolved {
		return nil, domain.ErrGapAlreadyResolved
	}
	g.Status = domain.GapResolved
	resolver := meta.ActorID
	g.ResolvedBy = &resolver
	return g, nil
}

func evalRouter(st store.Store) *chi.Mux {
	logger, _ := zap.NewDevelopment()
	r := chi.NewRouter()
	RegisterRoutes(r, New(st, &mockPublisher{}, &mockAuthzClient{}, logger))
	return r
}

func send(r http.Handler, method, path, principal string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", "tenant-001")
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestEvaluateScoresAndIsListed(t *testing.T) {
	r := evalRouter(newEvalStore())
	w := send(r, "POST", "/v1/compliance-status/evaluate", "p-1", map[string]any{
		"legal_entity_id": "le-1", "jurisdiction_id": "GB", "domain_name": "TAX",
		"total_obligations": 4, "fulfilled_obligations": 4,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("evaluate: %d %s", w.Code, w.Body)
	}
	var c domain.ComplianceHealth
	_ = json.Unmarshal(w.Body.Bytes(), &c)
	if c.OverallStatus != domain.EvaluationCompliant || c.HealthScore != 100 || c.CreatedBy != "p-1" {
		t.Fatalf("evaluation = %+v", c)
	}
	// /evaluations is a static route: not read as a compliance_status_id.
	w = send(r, "GET", "/v1/compliance-status/evaluations", "p-1", nil)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"compliance_status_records"`)) {
		t.Fatalf("list evaluations: %d %s", w.Code, w.Body)
	}
}

func TestEvaluateRefusesAnotherActor(t *testing.T) {
	w := send(evalRouter(newEvalStore()), "POST", "/v1/compliance-status/evaluate", "p-1", map[string]any{
		"legal_entity_id": "le-1", "jurisdiction_id": "GB", "created_by": "someone-else",
	})
	if w.Code != http.StatusForbidden || !bytes.Contains(w.Body.Bytes(), []byte(codeActorMismatch)) {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

func TestGapResolvedOnlyByAnotherPrincipal(t *testing.T) {
	r := evalRouter(newEvalStore())
	w := send(r, "POST", "/v1/compliance-status/gaps", "author", map[string]any{
		"legal_entity_id": "le-1", "jurisdiction_id": "GB", "domain_name": "TAX", "gap_type": "MISSING_FILING",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create gap: %d %s", w.Code, w.Body)
	}
	if w := send(r, "GET", "/v1/compliance-status/gaps", "author", nil); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("cgap-1")) {
		t.Fatalf("list gaps: %d %s", w.Code, w.Body)
	}
	if w := send(r, "POST", "/v1/compliance-status/gaps/cgap-1/resolve", "author", map[string]any{}); w.Code != http.StatusForbidden || !bytes.Contains(w.Body.Bytes(), []byte(codeSegregationOfDuties)) {
		t.Fatalf("resolve by author: %d %s", w.Code, w.Body)
	}
	if w := send(r, "POST", "/v1/compliance-status/gaps/cgap-1/resolve", "reviewer", map[string]any{"remediation_notes": "filed"}); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"RESOLVED"`)) {
		t.Fatalf("resolve by reviewer: %d %s", w.Code, w.Body)
	}
	if w := send(r, "POST", "/v1/compliance-status/gaps/cgap-1/resolve", "reviewer", map[string]any{}); w.Code != http.StatusConflict {
		t.Fatalf("second resolve: %d %s", w.Code, w.Body)
	}
}

func TestEvaluationRoutesNeedAPrincipal(t *testing.T) {
	r := evalRouter(newEvalStore())
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/compliance-status/evaluations"},
		{"GET", "/v1/compliance-status/gaps"},
		{"POST", "/v1/compliance-status/gaps"},
	} {
		body := map[string]any{"legal_entity_id": "le-1", "jurisdiction_id": "GB", "domain_name": "TAX", "gap_type": "X"}
		if w := send(r, c.method, c.path, "", body); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without principal: %d", c.method, c.path, w.Code)
		}
	}
}

func TestEvaluationRoutesWithoutEvaluationStore(t *testing.T) {
	// mockStore implements only Store: the routes answer 501, never a panic.
	w := send(evalRouter(newMockStore()), "GET", "/v1/compliance-status/gaps", "p-1", nil)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}
