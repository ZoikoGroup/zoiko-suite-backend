package clients_test

// Tracker PC-05a: reading the ZS-CONTROL engine's runs. "Could not ask" is never an answer.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/financial-close-svc/internal/domain"
)

type engineFake struct {
	status   int // non-zero: every call answers this status
	runs     []map[string]any
	run      map[string]any
	pops     map[string]any
	requests []*http.Request
}

func (f *engineFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests = append(f.requests, r.Clone(context.Background()))
		if r.Header.Get("X-Tenant-Id") != "tenant-1" || r.Header.Get("X-Principal-Id") != "principal-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		var body any
		switch r.URL.Path {
		case "/controls/v1/definitions":
			body = map[string]any{"items": []map[string]any{{"control_definition_id": "d1", "control_code": "FIN-CTRL-001"}, {"control_definition_id": "d2", "control_code": "FIN-CTRL-002"}}}
		case "/controls/v1/runs":
			body = map[string]any{"items": f.runs}
		case "/controls/v1/runs/r%2F1", "/controls/v1/runs/r/1":
			w.WriteHeader(http.StatusNotFound)
			return
		case "/controls/v1/runs/r1":
			body = f.run
		case "/controls/v1/runs/r1/population":
			body = f.pops
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEngine_DefinitionAndCurrentRun(t *testing.T) {
	f := &engineFake{runs: []map[string]any{
		{"run_id": "old", "legal_entity_id": "le-1", "period_id": "2026-10", "lifecycle_state": "CERTIFIED", "created_at": "2026-11-01T09:00:00Z"},
		{"run_id": "new", "legal_entity_id": "le-1", "period_id": "2026-10", "lifecycle_state": "EXECUTING", "created_at": "2026-11-03T09:00:00Z"},
		{"run_id": "replaced", "legal_entity_id": "le-1", "period_id": "2026-10", "lifecycle_state": "SUPERSEDED", "created_at": "2026-11-05T09:00:00Z"},
		{"run_id": "pointer", "legal_entity_id": "le-1", "period_id": "2026-10", "lifecycle_state": "CERTIFIED", "superseded_by_run_id": "x", "created_at": "2026-11-06T09:00:00Z"},
		{"run_id": "other-entity", "legal_entity_id": "le-2", "period_id": "2026-10", "lifecycle_state": "CERTIFIED", "created_at": "2026-11-07T09:00:00Z"},
		{"run_id": "other-period", "legal_entity_id": "le-1", "period_id": "2026-09", "lifecycle_state": "CERTIFIED", "created_at": "2026-11-07T09:00:00Z"},
	}}
	c := gateClients(t, f.server(t).URL)
	ctx := context.Background()
	def, err := c.EngineControlDefinitionID(ctx, "tenant-1", "principal-1", "FIN-CTRL-002")
	if err != nil || def != "d2" {
		t.Fatalf("definition %q %v", def, err)
	}
	if _, err := c.EngineControlDefinitionID(ctx, "tenant-1", "principal-1", "FIN-CTRL-099"); !errors.Is(err, domain.ErrEngineRunNotFound) {
		t.Fatalf("undefined control: %v", err)
	}
	run, err := c.FindCurrentEngineRun(ctx, "tenant-1", "principal-1", "d2", "le-1", "2026-10")
	if err != nil || run.RunID != "new" {
		t.Fatalf("current run %+v %v", run, err)
	}
	q := f.requests[len(f.requests)-1].URL.Query()
	if q.Get("control_definition_id") != "d2" || q.Get("legal_entity_id") != "le-1" || q.Get("period_id") != "2026-10" {
		t.Fatalf("asked %v", q)
	}
	f.runs = f.runs[2:4]
	if _, err := c.FindCurrentEngineRun(ctx, "tenant-1", "principal-1", "d2", "le-1", "2026-10"); !errors.Is(err, domain.ErrEngineRunNotFound) {
		t.Fatalf("only superseded runs: %v", err)
	}
}

func TestEngine_RunAndPopulations(t *testing.T) {
	f := &engineFake{
		run: map[string]any{"run_id": "r1", "legal_entity_id": "le-1", "control_definition_id": "d2", "rule_version": 3, "rule_digest": "rd",
			"period_id": "2026-10", "lifecycle_state": "CERTIFIED", "result_state": "PASS", "certification_state": "CERTIFIED", "version": 7},
		pops: map[string]any{"run_id": "r1", "populations": []map[string]any{{"population_id": "p", "side": "A", "row_count": 2,
			"control_totals": []map[string]any{{"currency": "GBP", "count": 2, "total": "10.00"}}, "population_hash": "h", "source_watermark": "w"}}},
	}
	c := gateClients(t, f.server(t).URL)
	ctx := context.Background()
	run, err := c.GetEngineRun(ctx, "tenant-1", "principal-1", "r1")
	if err != nil || run.Version != 7 || run.RuleDigest != "rd" || run.CertificationState != "CERTIFIED" {
		t.Fatalf("run %+v %v", run, err)
	}
	pops, err := c.GetEnginePopulations(ctx, "tenant-1", "principal-1", "r1")
	if err != nil || len(pops) != 1 || pops[0].PopulationHash != "h" || pops[0].Totals[0].Total != "10.00" {
		t.Fatalf("pops %+v %v", pops, err)
	}
	if _, err := c.GetEngineRun(ctx, "tenant-1", "principal-1", "r/1"); !errors.Is(err, domain.ErrEngineRunNotFound) {
		t.Fatalf("unknown run: %v", err)
	}
	// An answer about another run is not an answer.
	f.run["run_id"] = "r2"
	if _, err := c.GetEngineRun(ctx, "tenant-1", "principal-1", "r1"); !errors.Is(err, domain.ErrFinancialControlUnavailable) {
		t.Fatalf("another run's answer: %v", err)
	}
	f.pops["run_id"] = "r2"
	if _, err := c.GetEnginePopulations(ctx, "tenant-1", "principal-1", "r1"); !errors.Is(err, domain.ErrFinancialControlUnavailable) {
		t.Fatalf("another run's populations: %v", err)
	}
}

func TestEngine_NoAnswerIsUnavailable(t *testing.T) {
	ctx := context.Background()
	for _, status := range []int{http.StatusInternalServerError, http.StatusForbidden, http.StatusUnauthorized} {
		f := &engineFake{status: status}
		c := gateClients(t, f.server(t).URL)
		if _, err := c.EngineControlDefinitionID(ctx, "tenant-1", "principal-1", "FIN-CTRL-002"); !errors.Is(err, domain.ErrFinancialControlUnavailable) {
			t.Fatalf("%d: %v", status, err)
		}
		if _, err := c.GetEngineRun(ctx, "tenant-1", "principal-1", "r1"); !errors.Is(err, domain.ErrFinancialControlUnavailable) {
			t.Fatalf("%d run: %v", status, err)
		}
	}
	srv := (&engineFake{}).server(t)
	srv.Close()
	if _, err := gateClients(t, srv.URL).GetEnginePopulations(ctx, "tenant-1", "principal-1", "r1"); !errors.Is(err, domain.ErrFinancialControlUnavailable) {
		t.Fatalf("down: %v", err)
	}
	if _, err := gateClients(t, "").GetEngineRun(ctx, "tenant-1", "principal-1", "r1"); !errors.Is(err, domain.ErrFinancialControlUnavailable) {
		t.Fatalf("unconfigured: %v", err)
	}
}
