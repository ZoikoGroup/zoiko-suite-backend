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
	"zoiko.io/payroll-run-svc/internal/fxrates"
)

// RateReader is the approved-rate lookup (tenant-entity-registry-svc, REF-03).
type RateReader interface {
	Explain(ctx context.Context, tenantID, principalID, legalEntityID, authorization string, q fxrates.Query) (*domain.FXRate, error)
}

type RunTranslationStore interface {
	GetPayrollRun(ctx context.Context, id string) (*domain.PayrollRun, error)
	GetPaySlipsByRun(ctx context.Context, runID string) ([]domain.PaySlip, error)
}

// RunTranslationHandler serves a run's reporting-currency view (spec F10, AT-10, D06).
type RunTranslationHandler struct {
	store  RunTranslationStore
	authz  AuthZClient
	rates  RateReader
	policy domain.FXPolicy
	log    *zap.Logger
}

func NewRunTranslation(st RunTranslationStore, authz AuthZClient, rates RateReader, policy domain.FXPolicy, log *zap.Logger) *RunTranslationHandler {
	return &RunTranslationHandler{store: st, authz: authz, rates: rates, policy: policy, log: log}
}

func RegisterRunTranslationRoutes(r chi.Router, h *RunTranslationHandler) {
	r.Get("/v1/payroll/runs/{run_id}/translation", h.Get)
}

const runTranslationNote = "The local amounts are the cash obligation and are unchanged. A translation is a separate presentation view at an approved rate; the reporting currency, rate type and date basis are deployment policy, not decided here, and a missing approved rate is reported, never replaced by another date or an unapproved rate."

// Get is GET /v1/payroll/runs/{run_id}/translation.
func (h *RunTranslationHandler) Get(w http.ResponseWriter, r *http.Request) {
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
		h.log.Error("run translation: load run", zap.Error(err))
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
	slips, err := h.store.GetPaySlipsByRun(r.Context(), run.RunID)
	if err != nil {
		h.log.Error("run translation: load slips", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return
	}
	out := h.translate(r, tenant, principal, run, slips)
	writeJSON(w, http.StatusOK, out)
}

// translate decides the view. Every non-translating state says why in Reason and leaves Local
// intact; it never falls back to another rate.
func (h *RunTranslationHandler) translate(r *http.Request, tenant, principal string, run *domain.PayrollRun, slips []domain.PaySlip) domain.RunTranslation {
	out := domain.RunTranslation{
		PayrollRunID: run.RunID, Local: domain.LocalAmounts(run), Policy: h.policy,
		Rounding: domain.TranslationRounding, PresentationOnly: true, Note: runTranslationNote,
	}
	if run.PaymentCurrency != nil {
		out.LocalCurrency = *run.PaymentCurrency
	}
	if missing := h.policy.Missing(); len(missing) > 0 {
		out.Status = domain.TranslationNotConfigured
		out.Reason = "No reporting-currency policy is configured (owner decision D06). Not set: " + strings.Join(missing, ", ") + "."
		return out
	}
	if problems := h.policy.Problems(); len(problems) > 0 {
		out.Status = domain.TranslationPolicyInvalid
		out.Reason = strings.Join(problems, "; ") + "."
		return out
	}
	out.ReportingCurrency = h.policy.ReportingCurrency
	if out.LocalCurrency == "" {
		out.Status = domain.TranslationLocalCurrencyUnknown
		out.Reason = "The run has no payment currency; it is never inferred, so there is nothing to translate from."
		return out
	}
	for _, s := range slips {
		if s.Currency != out.LocalCurrency {
			out.Status = domain.TranslationMixedCurrency
			out.Reason = "A pay slip is in " + s.Currency + " but the run pays in " + out.LocalCurrency + "; amounts in different currencies are not added together or translated as one."
			return out
		}
	}
	if out.LocalCurrency == h.policy.ReportingCurrency {
		out.Status = domain.TranslationSameCurrency
		out.Reason = "The run is already in the reporting currency; no rate applies."
		t := out.Local
		out.Translated = &t
		return out
	}
	date, err := h.policy.ValuationDate(run)
	if err != nil {
		out.Status = domain.TranslationRateMissing
		out.Reason = "No valuation date: " + err.Error() + "."
		return out
	}
	out.ValuationDate = date
	if h.rates == nil {
		out.Status = domain.TranslationUnavailable
		out.Reason = "No rate registry is configured for this deployment."
		return out
	}
	rate, err := h.rates.Explain(r.Context(), tenant, principal, run.LegalEntityID, r.Header.Get("Authorization"), fxrates.Query{
		Base: out.LocalCurrency, Quote: h.policy.ReportingCurrency, RateType: h.policy.RateType,
		MarketDate: date, SetName: h.policy.SetName, Via: h.policy.Via,
	})
	switch {
	case errors.Is(err, fxrates.ErrRateMissing):
		out.Status = domain.TranslationRateMissing
		out.Reason = "No approved " + h.policy.RateType + " rate for " + out.LocalCurrency + "/" + h.policy.ReportingCurrency + " on " + date + ". No other date or unapproved rate is used."
		return out
	case errors.Is(err, fxrates.ErrForbidden):
		out.Status = domain.TranslationRefused
		out.Reason = "The rate registry did not allow this caller to read rates."
		return out
	case err != nil:
		h.log.Warn("run translation: rate lookup failed", zap.String("payroll_run_id", run.RunID), zap.Error(err))
		out.Status = domain.TranslationUnavailable
		out.Reason = "The rate registry could not be reached; nothing is assumed about the rate."
		return out
	}
	t, err := domain.TranslateAmounts(out.Local, rate.Rate)
	if err != nil {
		h.log.Error("run translation: bad rate", zap.Error(err))
		out.Status = domain.TranslationUnavailable
		out.Reason = "The registry's rate could not be used."
		return out
	}
	out.Rate, out.Translated, out.Status = rate, &t, domain.TranslationTranslated
	out.Reason = "Translated at the approved rate shown, valued on " + date + " (" + h.policy.DateBasis + ")."
	return out
}
