package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/store"
)

type raStore struct {
	run     *domain.PayrollRun
	refs    []domain.PayrollRunRef
	entries []store.RunAuditEntry
	gotIDs  []string
}

func (s *raStore) GetPayrollRun(context.Context, string) (*domain.PayrollRun, error) {
	if s.run == nil {
		return nil, domain.ErrPayrollRunNotFound
	}
	return s.run, nil
}
func (s *raStore) ListPayrollRunRefs(context.Context, store.RunRefFilter) ([]domain.PayrollRunRef, error) {
	return s.refs, nil
}
func (s *raStore) GetPayrollResultByRef(_ context.Context, ref string) (*domain.PayrollResult, error) {
	if ref == "rr1" {
		return &domain.PayrollResult{ResultID: "res-1"}, nil
	}
	return nil, domain.ErrResultNotFound
}
func (s *raStore) ListRunAuditTrail(_ context.Context, ids []string, _ int) ([]store.RunAuditEntry, error) {
	s.gotIDs = ids
	return s.entries, nil
}

func raGet(t *testing.T, st *raStore, az rdAuthz, principal string) (int, RunAuditTrail) {
	t.Helper()
	r := chi.NewRouter()
	RegisterRunAuditRoutes(r, NewRunAudit(st, az, zap.NewNop()))
	req := httptest.NewRequest(http.MethodGet, "/v1/payroll/runs/"+rdRunID+"/audit-trail", nil)
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var out RunAuditTrail
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestRunAudit_NoPrincipalIs401(t *testing.T) {
	if code, _ := raGet(t, &raStore{run: rdRun()}, rdAuthz{}, ""); code != 401 {
		t.Fatalf("code=%d", code)
	}
}

func TestRunAudit_UnknownRunIs404(t *testing.T) {
	if code, _ := raGet(t, &raStore{}, rdAuthz{}, "p1"); code != 404 {
		t.Fatalf("code=%d", code)
	}
}

func TestRunAudit_DeniedIs403(t *testing.T) {
	az := rdAuthz{deny: map[string]bool{actionRunView: true}}
	if code, _ := raGet(t, &raStore{run: rdRun()}, az, "p1"); code != 403 {
		t.Fatalf("code=%d", code)
	}
}

func TestRunAudit_ReadsRunAndItsRunRefs(t *testing.T) {
	st := &raStore{
		run:     rdRun(),
		refs:    []domain.PayrollRunRef{{RunRefID: "rr1", SourceSystemID: "zoiko-payroll", SourceRunID: rdRunID}},
		entries: []store.RunAuditEntry{{Sequence: 1, EventType: "payroll.run.initiated"}},
	}
	code, out := raGet(t, st, rdAuthz{}, "p1")
	if code != 200 || len(out.Entries) != 1 || out.Truncated {
		t.Fatalf("code=%d out=%+v", code, out)
	}
	want := []string{rdRunID, "rr1", "zoiko-payroll|" + rdRunID, "res-1"}
	if len(st.gotIDs) != len(want) || st.gotIDs[0] != want[0] || st.gotIDs[1] != want[1] || st.gotIDs[2] != want[2] || st.gotIDs[3] != want[3] {
		t.Errorf("object ids: %v", st.gotIDs)
	}
}

func TestRunAudit_EmptyIsAnEmptyList(t *testing.T) {
	st := &raStore{run: rdRun(), entries: []store.RunAuditEntry{}}
	rec := httptest.NewRecorder()
	r := chi.NewRouter()
	RegisterRunAuditRoutes(r, NewRunAudit(st, rdAuthz{}, zap.NewNop()))
	req := httptest.NewRequest(http.MethodGet, "/v1/payroll/runs/"+rdRunID+"/audit-trail", nil)
	req.Header.Set("X-Principal-Id", "p1")
	r.ServeHTTP(rec, req)
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if string(raw["entries"]) != "[]" {
		t.Fatalf("entries=%s", raw["entries"])
	}
}
