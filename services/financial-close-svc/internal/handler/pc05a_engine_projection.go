package handler

// Tracker PC-05a (CTO directive ZS-FIN-CTO-002 D1/D2): ACC-06's AP and AR controls mirror the ZS-CONTROL engine
// (financial-control-svc FIN-CTRL-002 AP to GL, FIN-CTRL-001 AR to GL). See domain/pc05a_engine_projection.go.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
)

// engineControlUnavailableIssue and engineControlNotReliableIssue are the close blockers of an engine-mirrored control.
const (
	engineControlUnavailableIssue = "subledger_control_engine_unavailable: the %s control (run %s) mirrors engine run %s, and financial-control-svc could not be asked to confirm it; the close cannot rely on it"
	engineControlNotReliableIssue = "subledger_control_engine_not_reliable: the %s control (run %s) mirrors engine run %s: %s"
)

// engineProjectionRequested reports whether req is mirrored from the engine (AP and AR unless TOTALS_DIAGNOSTIC), and
// validates the source. On an invalid source it has written 400 and ok is false.
func engineProjectionRequested(w http.ResponseWriter, req domain.RunSubledgerControlRequest) (code string, engine, ok bool) {
	code, mapped := domain.EngineControlCode(req.Subledger)
	switch req.Source {
	case "":
		if req.EngineRunID != "" && !mapped {
			writeError(w, http.StatusBadRequest, "invalid_source", "engine_run_id applies only to AP and AR controls")
			return "", false, false
		}
		return code, mapped, true
	case domain.ControlSourceEngine:
		if !mapped {
			writeError(w, http.StatusBadRequest, "invalid_source", "only AP and AR controls are run by the engine; "+req.Subledger+" is measured by ACC-06")
			return "", false, false
		}
		return code, true, true
	case domain.ControlSourceTotalsDiagnostic:
		if req.EngineRunID != "" {
			writeError(w, http.StatusBadRequest, "invalid_source", "engine_run_id cannot be used with TOTALS_DIAGNOSTIC")
			return "", false, false
		}
		return "", false, true
	}
	writeError(w, http.StatusBadRequest, "invalid_source", "source must be ENGINE or TOTALS_DIAGNOSTIC")
	return "", false, false
}

// recordEngineProjection records an ACC-06 run mirroring the engine's run of controlCode for req's entity and period
// (req.EngineRunID, or the engine's current run). The caller has authorized the principal and claimed nothing yet.
func (h *Handler) recordEngineProjection(w http.ResponseWriter, r *http.Request, idemKey, idemFP, correlationID, principalID, tenantID, controlCode string, req domain.RunSubledgerControlRequest) {
	ctx := r.Context()
	defID, err := h.clients.EngineControlDefinitionID(ctx, tenantID, principalID, controlCode)
	if err != nil {
		h.writeEngineErr(w, err)
		return
	}
	var run *domain.EngineRun
	if req.EngineRunID != "" {
		run, err = h.clients.GetEngineRun(ctx, tenantID, principalID, req.EngineRunID)
	} else {
		run, err = h.clients.FindCurrentEngineRun(ctx, tenantID, principalID, defID, req.LegalEntityID, req.FiscalPeriod)
	}
	if err != nil {
		h.writeEngineErr(w, err)
		return
	}
	if run.ControlDefinitionID != defID {
		h.writeEngineErr(w, fmt.Errorf("%w: run %s is not %s", domain.ErrEngineRunMismatch, run.RunID, controlCode))
		return
	}
	pops, err := h.clients.GetEnginePopulations(ctx, tenantID, principalID, run.RunID)
	if err != nil {
		h.writeEngineErr(w, err)
		return
	}
	proj, err := domain.ProjectEngineRun(*run, pops, controlCode, req.LegalEntityID, req.FiscalPeriod)
	if err != nil {
		h.writeEngineErr(w, err)
		return
	}
	rec := &domain.SubledgerControlRun{
		ControlRunID: uuid.NewString(), TenantID: tenantID, LegalEntityID: req.LegalEntityID, FiscalPeriod: req.FiscalPeriod,
		Subledger: req.Subledger, ControlAccountCode: "engine " + controlCode,
		SubledgerTotalAmount: proj.SubledgerTotal, GLControlBalanceAmount: proj.GLBalance, DifferenceAmount: proj.Difference,
		Status: proj.Status, RunAt: time.Now().UTC(), RunByPrincipalID: principalID,
		PopulationAssertion: proj.PopulationAssertion, Engine: &proj.Projection, EngineReasons: proj.Reasons,
	}
	replay, err := h.store.CreateControlRunClaimed(ctx, rec, correlationID, principalID, idemKey, idemFP)
	if err != nil {
		if writeClaimErr(w, err) || h.writeControlGovernanceErr(w, err) {
			return
		}
		h.log.Error("failed to record the engine projection of a control run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
		return
	}
	writeCreateResult(w, replay, rec)
}

func (h *Handler) writeEngineErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrEngineRunNotFound):
		writeError(w, http.StatusConflict, "engine_run_not_found", err.Error()+"; run the control in financial-control-svc first")
	case errors.Is(err, domain.ErrEngineRunMismatch):
		writeError(w, http.StatusConflict, "engine_run_mismatch", err.Error())
	case errors.Is(err, domain.ErrFinancialControlUnavailable):
		writeError(w, http.StatusServiceUnavailable, "financial_control_unavailable", err.Error())
	default:
		h.log.Error("engine projection failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "financial_control_unavailable", err.Error())
	}
}

// engineRelianceIssue asks the engine, now, whether the close can rely on the engine run run mirrors: "" when it can,
// else the blocker. The projection itself never grants close (ZS-FIN-CTO-002 D2 "projection lag cannot grant close").
// live is the engine's answer, for the close's reliance evidence.
func (h *Handler) engineRelianceIssue(ctx context.Context, tenantID, principalID string, run domain.SubledgerControlRun) (issue string, live *domain.EngineProjection) {
	label := run.Subledger
	if run.Engine == nil {
		return "", nil
	}
	er, err := h.clients.GetEngineRun(ctx, tenantID, principalID, run.Engine.EngineRunID)
	var pops []domain.EnginePopulation
	if err == nil {
		pops, err = h.clients.GetEnginePopulations(ctx, tenantID, principalID, run.Engine.EngineRunID)
	}
	if err != nil {
		h.log.Warn("could not confirm an engine control at close", zap.String("engine_run_id", run.Engine.EngineRunID), zap.Error(err))
		return fmt.Sprintf(engineControlUnavailableIssue, label, run.ControlRunID, run.Engine.EngineRunID), nil
	}
	if why := domain.EngineRelianceIssue(*run.Engine, *er, pops); why != "" {
		return fmt.Sprintf(engineControlNotReliableIssue, label, run.ControlRunID, run.Engine.EngineRunID, why), nil
	}
	proj, err := domain.ProjectEngineRun(*er, pops, run.Engine.ControlCode, run.LegalEntityID, run.FiscalPeriod)
	if err != nil {
		return fmt.Sprintf(engineControlNotReliableIssue, label, run.ControlRunID, run.Engine.EngineRunID, err.Error()), nil
	}
	return "", &proj.Projection
}

// confirmEngineReliance re-checks, live, every matched control that mirrors an engine run: one the engine no longer
// confirms becomes a blocker instead of a reliance.
func (h *Handler) confirmEngineReliance(ctx context.Context, tenantID, principalID string, runs []domain.SubledgerControlRun, matched []domain.RelianceControlRun) (issues []string, kept []domain.RelianceControlRun) {
	byID := make(map[string]domain.SubledgerControlRun, len(runs))
	for _, run := range runs {
		byID[run.ControlRunID] = run
	}
	for _, m := range matched {
		run, ok := byID[m.ControlRunID]
		if !ok || run.Engine == nil {
			kept = append(kept, m)
			continue
		}
		issue, live := h.engineRelianceIssue(ctx, tenantID, principalID, run)
		if issue != "" {
			issues = append(issues, issue)
			continue
		}
		m.Engine = live
		kept = append(kept, m)
	}
	return issues, kept
}
