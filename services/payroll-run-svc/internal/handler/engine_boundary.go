package handler

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
)

// EngineBoundary reports which part of payroll this service orchestrates and which part a
// calculation engine owns, as the running deployment is configured (spec decisions D01, D03).
// It states configuration facts. It does not decide the boundary or certify any engine.
type EngineBoundary struct {
	TaxMode           string // "engine" or "placeholder"
	TaxCertified      bool   // the operator's declaration, not something this service verifies
	ReconTolerance    string // as configured; empty is exact
	RequiredApprovals int
}

type EngineBoundaryHandler struct {
	cfg   EngineBoundary
	authz AuthZClient
	log   *zap.Logger
}

func NewEngineBoundary(cfg EngineBoundary, authz AuthZClient, log *zap.Logger) *EngineBoundaryHandler {
	return &EngineBoundaryHandler{cfg: cfg, authz: authz, log: log}
}

func RegisterEngineBoundaryRoutes(r chi.Router, h *EngineBoundaryHandler) {
	r.Get("/v1/payroll/engine", h.Get)
}

type engineBoundaryView struct {
	Orchestration struct {
		Service string   `json:"service"`
		Owns    []string `json:"owns"`
	} `json:"orchestration"`
	CalculationEngine struct {
		Service           string `json:"service"`
		Mode              string `json:"mode"`
		CertifiedDeclared bool   `json:"certified_declared"`
		Statutory         string `json:"statutory_amounts"`
		Warning           string `json:"warning,omitempty"`
	} `json:"calculation_engine"`
	Reconciliation struct {
		Tolerance string `json:"tolerance"`
		Exact     bool   `json:"exact"`
		Basis     string `json:"basis"`
	} `json:"reconciliation"`
	Approvals struct {
		RequiredSigners int    `json:"required_signers"`
		DigestFormat    string `json:"calculation_digest_format"`
		Signing         string `json:"signing"`
	} `json:"approvals"`
	OpenDecisions []string `json:"open_decisions"`
	Note          string   `json:"note"`
}

func (h *EngineBoundaryHandler) view() engineBoundaryView {
	var v engineBoundaryView
	v.Orchestration.Service = "payroll-run-svc"
	v.Orchestration.Owns = []string{
		"run lifecycle and calculation snapshots", "independent run approval", "payment instructions and release gates",
		"payroll journals to the ledger", "reconciliation and the period close gate", "linking statutory filings and the reporting-currency view to a run",
	}
	v.CalculationEngine.Service = "payroll-tax-svc"
	v.CalculationEngine.Mode = h.cfg.TaxMode
	v.CalculationEngine.CertifiedDeclared = h.cfg.TaxCertified
	switch {
	case h.cfg.TaxMode != "engine":
		v.CalculationEngine.Statutory = "NOT_FROM_ENGINE"
		v.CalculationEngine.Warning = "Tax is a placeholder rate, not a statutory calculation. Do not treat results as certified."
	case !h.cfg.TaxCertified:
		v.CalculationEngine.Statutory = "FROM_ENGINE_UNCERTIFIED"
		v.CalculationEngine.Warning = "Tax comes from the engine, but no one has declared the engine certified for this deployment; results carry TAX_ENGINE_UNCERTIFIED."
	default:
		v.CalculationEngine.Statutory = "FROM_ENGINE_CERTIFICATION_DECLARED"
	}
	v.Reconciliation.Tolerance = h.cfg.ReconTolerance
	if strings.TrimSpace(v.Reconciliation.Tolerance) == "" {
		v.Reconciliation.Tolerance = "0"
	}
	v.Reconciliation.Exact = v.Reconciliation.Tolerance == "0" || strings.Trim(v.Reconciliation.Tolerance, "0.") == ""
	v.Reconciliation.Basis = "absolute amount in the run currency; a difference inside it is still shown on its line"
	v.Approvals.RequiredSigners = h.cfg.RequiredApprovals
	v.Approvals.DigestFormat = "payroll-calculation/v1 (SHA-256 over run, version, currency, totals and every slip in employee order)"
	v.Approvals.Signing = "each signer's receipt is bound to the digest; the digest itself carries no separate cryptographic signature"
	v.OpenDecisions = []string{
		"D01: confirm the boundary between this orchestration and the certified Zoiko Payroll calculation engine (Payroll Architecture).",
		"D03: approve the reconciliation tolerance, exception severity and signed calculation digest format (Finance / Payroll Engineering).",
	}
	v.Note = "This reports how the deployment is configured. It does not decide D01 or D03 and does not certify any engine."
	return v
}

func (h *EngineBoundaryHandler) Get(w http.ResponseWriter, r *http.Request) {
	principal := strings.TrimSpace(r.Header.Get("X-Principal-Id"))
	if principal == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return
	}
	entity := strings.TrimSpace(r.Header.Get("X-Legal-Entity-Id"))
	if entity == "" {
		writeError(w, http.StatusBadRequest, "validation_failed", "X-Legal-Entity-Id is required")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, entity, actionRunView); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "forbidden", err.Error())
		} else {
			writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, h.view())
}
