package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/filings"
)

// FilingReader lists the statutory filings registered against a payroll run.
type FilingReader interface {
	ForRun(ctx context.Context, tenantID, principalID, legalEntityID, payrollRunID string) ([]domain.RunFiling, error)
}

type RunFilingsStore interface {
	GetPayrollRun(ctx context.Context, id string) (*domain.PayrollRun, error)
}

type RunFilingsHandler struct {
	store   RunFilingsStore
	authz   AuthZClient
	filings FilingReader
	log     *zap.Logger
}

func NewRunFilings(st RunFilingsStore, authz AuthZClient, fr FilingReader, log *zap.Logger) *RunFilingsHandler {
	return &RunFilingsHandler{store: st, authz: authz, filings: fr, log: log}
}

func RegisterRunFilingsRoutes(r chi.Router, h *RunFilingsHandler) {
	r.Get("/v1/payroll/runs/{run_id}/filings", h.Get)
}

// FilingGate adds each payroll run's statutory filings to a close gate
// (AT-19: close is refused while filings are incomplete). Filings are read as
// this service. It fails closed: an unreadable filing record is a blocker.
// Require makes a run with no registered filing a blocker. A nil *FilingGate
// means the deployment does not check filings, which the gate says.
type FilingGate struct {
	Reader  FilingReader
	Require bool
	Log     *zap.Logger
}

func (fg *FilingGate) Apply(ctx context.Context, tenant string, g *domain.CloseGate) {
	if g == nil || len(g.PayrollRuns) == 0 {
		return
	}
	if fg == nil || fg.Reader == nil {
		g.Warnings = append(g.Warnings, domain.GateBlocker{Code: domain.GateFilingsNotChecked, Detail: "statutory filings are not checked by this deployment (no filing-tracker configured)"})
		return
	}
	for _, run := range g.PayrollRuns {
		if run.PayrollRunID == "" {
			g.Warnings = append(g.Warnings, domain.GateBlocker{Code: domain.GateFilingNotLinkable, ResultID: run.ResultID, RunRefID: run.RunRefID,
				Detail: "this result did not come from a payroll run here, so its filings cannot be read against it"})
			continue
		}
		fs, err := fg.Reader.ForRun(ctx, tenant, filings.ServicePrincipal, g.LegalEntityID, run.PayrollRunID)
		if err != nil {
			if fg.Log != nil {
				fg.Log.Warn("close gate: filings unreadable", zap.String("payroll_run_id", run.PayrollRunID), zap.Error(err))
			}
			g.Blockers = append(g.Blockers, domain.GateBlocker{Code: domain.GateFilingsUnreadable, ResultID: run.ResultID, RunRefID: run.RunRefID,
				Subject: run.PayrollRunID, Detail: "statutory filings for payroll run " + run.PayrollRunID + " could not be read: " + err.Error()})
			continue
		}
		blockers, warnings := domain.FilingGateFindings(run.PayrollRunID, fs, fg.Require)
		for _, b := range blockers {
			b.ResultID, b.RunRefID = run.ResultID, run.RunRefID
			g.Blockers = append(g.Blockers, b)
		}
		for _, w := range warnings {
			w.ResultID, w.RunRefID = run.ResultID, run.RunRefID
			g.Warnings = append(g.Warnings, w)
		}
	}
	g.Reopen()
}

// RunFilings is GET /v1/payroll/runs/{id}/filings (spec F09): each filing with
// its submission and the authority's answer, and a summary in which only an
// acknowledged filing counts as done.
type RunFilings struct {
	PayrollRunID string               `json:"payroll_run_id"`
	Filings      []domain.RunFiling   `json:"filings"`
	Summary      domain.FilingSummary `json:"summary"`
	Note         string               `json:"note"`
}

const runFilingsNote = "Filings are recorded in filing-tracker-svc against this run. A filing is complete only when the authority's acknowledgement is recorded; a sent filing awaits it. Which returns are due is not decided here."

func (h *RunFilingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	principal := strings.TrimSpace(r.Header.Get("X-Principal-Id"))
	tenant := strings.TrimSpace(r.Header.Get("X-Tenant-Id"))
	if principal == "" || tenant == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return
	}
	runID := chi.URLParam(r, "run_id")
	if _, err := uuid.Parse(runID); err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "run_id must be a UUID")
		return
	}
	run, err := h.store.GetPayrollRun(r.Context(), runID)
	if errors.Is(err, domain.ErrPayrollRunNotFound) {
		writeError(w, http.StatusNotFound, "run_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("run filings: load run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, run.LegalEntityID, actionRunView); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "forbidden", err.Error())
		} else {
			writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
		}
		return
	}
	// Read as the caller: seeing filings needs filing-tracker's own read
	// permission, not only the run's.
	fs, err := h.filings.ForRun(r.Context(), tenant, principal, run.LegalEntityID, run.RunID)
	switch {
	case errors.Is(err, filings.ErrForbidden):
		writeError(w, http.StatusForbidden, "filings_forbidden", err.Error())
		return
	case err != nil:
		h.log.Warn("run filings: filing-tracker read failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "filings_unavailable", "statutory filings could not be read; nothing is assumed about them")
		return
	}
	writeJSON(w, http.StatusOK, RunFilings{PayrollRunID: run.RunID, Filings: fs, Summary: domain.SummarizeFilings(fs), Note: runFilingsNote})
}
