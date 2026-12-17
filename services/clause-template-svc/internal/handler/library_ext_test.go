package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/clause-template-svc/internal/authz"
	"zoiko.io/clause-template-svc/internal/domain"
	"zoiko.io/clause-template-svc/internal/store"
)

type stubExt struct {
	store.LibraryExtStore
	found    []domain.ClauseSummary
	problems []domain.TemplateClauseProblem
}

func (s *stubExt) FindApprovedClauses(context.Context, store.FindClauseFilter) ([]domain.ClauseSummary, error) {
	return s.found, nil
}

func (s *stubExt) GetClauseAsOf(_ context.Context, id, date string) (*domain.ClauseAsOf, error) {
	return &domain.ClauseAsOf{ClauseID: id, Date: date, Standing: domain.StandingInForce}, nil
}

func (s *stubExt) TemplateClauseProblems(context.Context, string, string) ([]domain.TemplateClauseProblem, error) {
	return s.problems, nil
}

func (s *stubExt) NewClauseVersion(context.Context, string) (*domain.Clause, error) {
	return &domain.Clause{ClauseID: "cls-new"}, nil
}

func extRouter(st *stubStore, ext *stubExt, az AuthZClient) http.Handler {
	logger, _ := zap.NewDevelopment()
	h := New(st, az, logger).WithLibraryExt(ext)
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	RegisterLibraryExtRoutes(r, h)
	return r
}

func TestLibraryExt_RoutesCoexistWithTheMountedClauseRoutes(t *testing.T) {
	st := seededStub()
	r := extRouter(st, &stubExt{}, &stubAuthz{})

	// The new static and nested paths are reached ...
	for _, path := range []string{"/v1/clauses/cls-001/as-of?date=2026-03-01"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, buildRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, w.Code, w.Body.String())
		}
	}
	// ... and the existing ones still are.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, "/v1/clauses/cls-001", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("existing GET /v1/clauses/{id} = %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, "/v1/clauses/cls-001/versions", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("existing GET /v1/clauses/{id}/versions = %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, "/v1/clauses/approved?category=LIABILITY&jurisdiction_id=GB", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET /v1/clauses/approved with nothing in force = %d, want 404 (not routed as a clause id)", w.Code)
	}
	assertCoded(t, w, http.StatusNotFound, "no_applicable_clause")
}

func TestFindApprovedClause_OneNoneOrConflicting(t *testing.T) {
	st := seededStub()
	ext := &stubExt{}
	r := extRouter(st, ext, &stubAuthz{})
	q := "/v1/clauses/approved?category=LIABILITY&jurisdiction_id=GB&as_of=2026-03-01"

	ext.found = []domain.ClauseSummary{{ClauseID: "a"}}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, q, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("one clause = %d", w.Code)
	}

	ext.found = []domain.ClauseSummary{{ClauseID: "a"}, {ClauseID: "b"}}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, q, nil))
	assertCoded(t, w, http.StatusConflict, "conflicting_clauses")

	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, "/v1/clauses/approved?category=LIABILITY", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing jurisdiction = %d", w.Code)
	}
}

func TestApproveClause_AIAuthoredNeedsHumanConfirmation(t *testing.T) {
	st := newStubStore()
	submitter := "someone-else"
	st.clauses["cls-ai"] = &domain.Clause{ClauseID: "cls-ai", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.StatusLegalReview, SubmittedBy: &submitter, AuthoredByAI: true}
	r := extRouter(st, &stubExt{}, &stubAuthz{})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/clauses/cls-ai/approve", nil))
	assertCoded(t, w, http.StatusUnprocessableEntity, "human_review_required")
	if st.writes != 0 {
		t.Fatal("an unconfirmed AI-authored clause reached the store")
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/clauses/cls-ai/approve", map[string]any{"human_legal_review_confirmed": true}))
	if w.Code != http.StatusOK {
		t.Fatalf("confirmed approval = %d %s", w.Code, w.Body.String())
	}
}

func TestApproveTemplate_RefusedWhileItsClausesAreNotInForce(t *testing.T) {
	st := seededStub()
	ext := &stubExt{problems: []domain.TemplateClauseProblem{{ClauseID: "cls-x", Problem: "RETIRED"}}}
	r := extRouter(st, ext, &stubAuthz{})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/templates/tmpl-001/approve", nil))
	assertCoded(t, w, http.StatusUnprocessableEntity, "template_clauses_not_in_force")

	ext.problems = nil
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/templates/tmpl-001/approve", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("approve with clauses in force = %d %s", w.Code, w.Body.String())
	}
}

func TestNewClauseVersion_NeedsClauseCreate(t *testing.T) {
	st := seededStub()
	r := extRouter(st, &stubExt{}, &stubAuthz{err: authz.ErrAuthorizationDenied})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/clauses/cls-001/new-version", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("denied = %d", w.Code)
	}
	r = extRouter(st, &stubExt{}, &stubAuthz{})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/clauses/cls-001/new-version", nil))
	if w.Code != http.StatusCreated {
		t.Fatalf("allowed = %d %s", w.Code, w.Body.String())
	}
	_ = errors.New
}
