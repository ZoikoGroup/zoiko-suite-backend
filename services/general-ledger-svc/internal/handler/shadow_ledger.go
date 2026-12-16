package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/shadowledger"
)

// Shadow Ledger (Blueprint Phase 3): Equivalence Reports comparing a legacy finance system's trial balance with a
// validated ZoikoSuite trial balance. Comparing writes evidence only, never to the ledger.
const (
	actionShadowCompare = "GL_SHADOW_LEDGER_COMPARE"
	actionShadowRead    = "GL_SHADOW_LEDGER_READ"
)

// ShadowLedgerStore is the persistence the Shadow Ledger routes need (PgStore implements it).
type ShadowLedgerStore interface {
	CreateShadowEquivalenceReport(ctx context.Context, tenantID string, req shadowledger.Request, tolerance string, principalID string) (*shadowledger.Report, bool, error)
	GetShadowEquivalenceReport(ctx context.Context, tenantID, reportID string) (*shadowledger.Report, error)
	ListShadowEquivalenceReports(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string, limit int) ([]shadowledger.Report, shadowledger.Summary, error)
}

// shadowReportList is the listing with the success rate.
type shadowReportList struct {
	Reports []shadowledger.Report `json:"reports"`
	Summary shadowledger.Summary  `json:"summary"`
}

func (h *Handler) shadowStore(w http.ResponseWriter) (ShadowLedgerStore, bool) {
	s, ok := h.store.(ShadowLedgerStore)
	if !ok {
		writeError(w, http.StatusNotImplemented, "shadow_ledger_not_configured", "")
	}
	return s, ok
}

// CreateShadowEquivalenceReport is POST /v1/shadow-ledger/equivalence-reports: 201 with a new report, 200 with the
// report already made for the same dataset, extract and tolerance; 409 when those figures were already compared under
// another source_system or source_extract_ref; 422 for an invalid extract or an unvalidated dataset.
func (h *Handler) CreateShadowEquivalenceReport(w http.ResponseWriter, r *http.Request) {
	var req shadowledger.Request
	if !decodeJSON(w, r, &req) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	tol, err := shadowledger.ValidateRequest(req)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "invalid_legacy_extract", strings.TrimPrefix(err.Error(), shadowledger.ErrInvalidExtract.Error()+": "))
		return
	}
	ss, ok := h.shadowStore(w)
	if !ok {
		return
	}
	tb, err := h.store.GetTrialBalance(r.Context(), tenantID, req.TrialBalanceSnapshotID)
	if !h.trialBalanceFound(w, err) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, tb.LegalEntityID, actionShadowCompare); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	rep, created, err := ss.CreateShadowEquivalenceReport(r.Context(), tenantID, req, shadowledger.Text(tol), principalID)
	switch {
	case errors.Is(err, domain.ErrShadowTrialBalanceNotValidated):
		writeError(w, http.StatusUnprocessableEntity, "trial_balance_not_validated", err.Error())
		return
	case errors.Is(err, domain.ErrShadowReportConflict):
		writeError(w, http.StatusConflict, "shadow_report_conflict", err.Error())
		return
	case !h.trialBalanceFound(w, err):
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, rep)
}

// GetShadowEquivalenceReport is GET /v1/shadow-ledger/equivalence-reports/{id}.
func (h *Handler) GetShadowEquivalenceReport(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	ss, ok := h.shadowStore(w)
	if !ok {
		return
	}
	rep, err := ss.GetShadowEquivalenceReport(r.Context(), tenantID, chi.URLParam(r, "id"))
	if errors.Is(err, domain.ErrShadowReportNotFound) {
		writeError(w, http.StatusNotFound, "shadow_report_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("shadow ledger: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, rep.LegalEntityID, actionShadowRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// ListShadowEquivalenceReports is GET /v1/shadow-ledger/equivalence-reports?legal_entity_id=&fiscal_period=&limit=,
// newest first, with the shadow-equivalence success rate over the latest report of each period and book in the whole
// scope (entity, and period when given), whatever the page size.
func (h *Handler) ListShadowEquivalenceReports(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entity := q.Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionShadowRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	ss, ok := h.shadowStore(w)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	reps, sum, err := ss.ListShadowEquivalenceReports(r.Context(), tenantID, entity, q.Get("fiscal_period"), limit)
	if err != nil {
		h.log.Error("shadow ledger: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, shadowReportList{Reports: reps, Summary: sum})
}
