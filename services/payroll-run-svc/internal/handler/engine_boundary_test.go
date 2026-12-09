package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

func boundary(t *testing.T, cfg EngineBoundary, entity string) (int, engineBoundaryView) {
	t.Helper()
	r := chi.NewRouter()
	RegisterEngineBoundaryRoutes(r, NewEngineBoundary(cfg, trAuthz{}, zap.NewNop()))
	req := httptest.NewRequest(http.MethodGet, "/v1/payroll/engine", nil)
	req.Header.Set("X-Principal-Id", "p")
	if entity != "" {
		req.Header.Set("X-Legal-Entity-Id", entity)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var v engineBoundaryView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	return w.Code, v
}

func TestEngineBoundaryNeverOverstatesCertification(t *testing.T) {
	_, v := boundary(t, EngineBoundary{TaxMode: "placeholder", TaxCertified: true}, "le")
	if v.CalculationEngine.Statutory != "NOT_FROM_ENGINE" || v.CalculationEngine.Warning == "" {
		t.Fatalf("placeholder must never read as statutory: %+v", v.CalculationEngine)
	}
	_, v = boundary(t, EngineBoundary{TaxMode: "engine"}, "le")
	if v.CalculationEngine.Statutory != "FROM_ENGINE_UNCERTIFIED" {
		t.Fatalf("%+v", v.CalculationEngine)
	}
	_, v = boundary(t, EngineBoundary{TaxMode: "engine", TaxCertified: true}, "le")
	if v.CalculationEngine.Statutory != "FROM_ENGINE_CERTIFICATION_DECLARED" || v.CalculationEngine.Warning != "" {
		t.Fatalf("%+v", v.CalculationEngine)
	}
	if len(v.OpenDecisions) != 2 {
		t.Fatal("open decisions must be listed, not hidden")
	}
}

func TestEngineBoundaryToleranceAndEntity(t *testing.T) {
	_, v := boundary(t, EngineBoundary{TaxMode: "engine", ReconTolerance: ""}, "le")
	if !v.Reconciliation.Exact || v.Reconciliation.Tolerance != "0" {
		t.Fatalf("%+v", v.Reconciliation)
	}
	_, v = boundary(t, EngineBoundary{TaxMode: "engine", ReconTolerance: "0.05"}, "le")
	if v.Reconciliation.Exact || v.Reconciliation.Tolerance != "0.05" {
		t.Fatalf("%+v", v.Reconciliation)
	}
	if code, _ := boundary(t, EngineBoundary{}, ""); code != http.StatusBadRequest {
		t.Fatal(code)
	}
}
