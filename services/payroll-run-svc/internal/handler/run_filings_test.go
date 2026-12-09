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
	"zoiko.io/payroll-run-svc/internal/filings"
)

type stubFilings struct {
	byRun  map[string][]domain.RunFiling
	err    error
	gotAs  []string
	gotRun []string
}

func (s *stubFilings) ForRun(_ context.Context, _, principal, _, runID string) ([]domain.RunFiling, error) {
	s.gotAs = append(s.gotAs, principal)
	s.gotRun = append(s.gotRun, runID)
	if s.err != nil {
		return nil, s.err
	}
	return s.byRun[runID], nil
}

func rfGet(t *testing.T, fr *stubFilings, az rdAuthz) (int, RunFilings, string) {
	t.Helper()
	r := chi.NewRouter()
	RegisterRunFilingsRoutes(r, NewRunFilings(&rdStore{run: rdRun()}, az, fr, zap.NewNop()))
	req := httptest.NewRequest(http.MethodGet, "/v1/payroll/runs/"+rdRunID+"/filings", nil)
	req.Header.Set("X-Principal-Id", "viewer")
	req.Header.Set("X-Tenant-Id", "t1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var out RunFilings
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func TestRunFilings_ReadsAsTheCallerAndSummarizes(t *testing.T) {
	fr := &stubFilings{byRun: map[string][]domain.RunFiling{rdRunID: {
		{FilingID: "f1", Status: domain.FilingSubmitted}, {FilingID: "f2", Status: domain.FilingConfirmed},
	}}}
	code, out, body := rfGet(t, fr, rdAuthz{})
	if code != 200 || len(out.Filings) != 2 || out.Summary.State != domain.FilingsAwaitingAuthority {
		t.Fatalf("got %d %s", code, body)
	}
	if fr.gotAs[0] != "viewer" {
		t.Fatalf("filings must be read as the caller, got %s", fr.gotAs[0])
	}
}

func TestRunFilings_RefusalsAndOutagesAreNotEmpty(t *testing.T) {
	if code, _, _ := rfGet(t, &stubFilings{}, rdAuthz{deny: map[string]bool{actionRunView: true}}); code != 403 {
		t.Fatalf("no run view: got %d, want 403", code)
	}
	if code, _, body := rfGet(t, &stubFilings{err: filings.ErrForbidden}, rdAuthz{}); code != 403 {
		t.Fatalf("filing read refused: got %d %s, want 403", code, body)
	}
	if code, _, body := rfGet(t, &stubFilings{err: filings.ErrUnavailable}, rdAuthz{}); code != 503 {
		t.Fatalf("filing-tracker down: got %d %s, want 503 (never an empty list)", code, body)
	}
}

func gateWith(runs ...domain.GateRun) *domain.CloseGate {
	return &domain.CloseGate{LegalEntityID: "le1", Period: "2026-11", Open: true, Blockers: []domain.GateBlocker{}, Warnings: []domain.GateBlocker{}, PayrollRuns: runs}
}

func TestFilingGate_ClosesUntilEveryFilingIsAcknowledged(t *testing.T) {
	fr := &stubFilings{byRun: map[string][]domain.RunFiling{"run-1": {{FilingID: "f1", Status: domain.FilingSubmitted}}}}
	fg := &FilingGate{Reader: fr, Require: true}

	g := gateWith(domain.GateRun{RunRefID: "rr1", ResultID: "res1", PayrollRunID: "run-1"})
	fg.Apply(context.Background(), "t1", g)
	if g.Open || len(g.Blockers) != 1 || g.Blockers[0].Code != domain.GateFilingAwaitingAuthority || g.Blockers[0].ResultID != "res1" {
		t.Fatalf("sent but unacknowledged must block (AT-19): %+v", g)
	}
	if fr.gotAs[0] != filings.ServicePrincipal {
		t.Fatalf("the gate reads filings as the service, got %s", fr.gotAs[0])
	}

	fr.byRun["run-1"] = []domain.RunFiling{{FilingID: "f1", Status: domain.FilingConfirmed}}
	g = gateWith(domain.GateRun{RunRefID: "rr1", ResultID: "res1", PayrollRunID: "run-1"})
	fg.Apply(context.Background(), "t1", g)
	if !g.Open {
		t.Fatalf("acknowledged filing: gate should be open: %+v", g)
	}
}

func TestFilingGate_FailsClosedAndSaysWhatItCannotCheck(t *testing.T) {
	g := gateWith(domain.GateRun{RunRefID: "rr1", ResultID: "res1", PayrollRunID: "run-1"})
	(&FilingGate{Reader: &stubFilings{err: filings.ErrUnavailable}, Require: true}).Apply(context.Background(), "t1", g)
	if g.Open || g.Blockers[0].Code != domain.GateFilingsUnreadable {
		t.Fatalf("unreadable filings must block: %+v", g)
	}

	g = gateWith(domain.GateRun{RunRefID: "rr1", ResultID: "res1", PayrollRunID: "run-1"})
	(&FilingGate{Reader: &stubFilings{}, Require: true}).Apply(context.Background(), "t1", g)
	if g.Open || g.Blockers[0].Code != domain.GateNoFilingRegistered {
		t.Fatalf("no filing registered, required: must block: %+v", g)
	}

	g = gateWith(domain.GateRun{RunRefID: "rr1", ResultID: "res1", PayrollRunID: "run-1"})
	(&FilingGate{Reader: &stubFilings{}, Require: false}).Apply(context.Background(), "t1", g)
	if !g.Open || g.Warnings[0].Code != domain.GateNoFilingRegistered {
		t.Fatalf("no filing registered, not required: warning only: %+v", g)
	}

	g = gateWith(domain.GateRun{RunRefID: "rr1", ResultID: "res1"})
	(&FilingGate{Reader: &stubFilings{}, Require: true}).Apply(context.Background(), "t1", g)
	if !g.Open || g.Warnings[0].Code != domain.GateFilingNotLinkable {
		t.Fatalf("result from another source: warning: %+v", g)
	}

	var none *FilingGate
	g = gateWith(domain.GateRun{RunRefID: "rr1", ResultID: "res1", PayrollRunID: "run-1"})
	none.Apply(context.Background(), "t1", g)
	if g.Warnings[0].Code != domain.GateFilingsNotChecked {
		t.Fatalf("unconfigured: the gate must say filings were not checked: %+v", g)
	}
	// An already-shut gate stays shut.
	g = gateWith(domain.GateRun{RunRefID: "rr1", ResultID: "res1", PayrollRunID: "run-1"})
	g.Open, g.Blockers = false, []domain.GateBlocker{{Code: domain.GateNoReconRun}}
	(&FilingGate{Reader: &stubFilings{byRun: map[string][]domain.RunFiling{"run-1": {{Status: domain.FilingConfirmed}}}}, Require: true}).Apply(context.Background(), "t1", g)
	if g.Open {
		t.Fatal("filings cannot open a gate the store shut")
	}
}
