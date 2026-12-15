package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/authz"
	"zoiko.io/bank-reconciliation-svc/internal/bankpop"
	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// ── POST /v1/reconciliation-runs ─────────────────────────────────────────────

// StartRun starts a new DRAFT reconciliation run for a bank account+date.
// Idempotent on (tenant, bank_account_id, statement_date, correlation_id).
func (h *Handler) StartRun(w http.ResponseWriter, r *http.Request) {
	var req domain.StartRunRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if req.BankAccountID == "" || req.StatementDate == "" || req.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id, bank_account_id, statement_date are required")
		return
	}
	if len(req.GLCashAccountCode) > 64 || (req.GLCashAccountCode != "" && strings.TrimSpace(req.GLCashAccountCode) == "") {
		writeError(w, http.StatusBadRequest, "invalid_field", "gl_cash_account_code must be 1-64 non-blank characters when given")
		return
	}
	if !h.ensureAccountScope(w, r, tenantID, principalID, req.BankAccountID, req.LegalEntityID) {
		return
	}

	run, created, err := h.store.StartRun(r.Context(), tenantID, req, principalID)
	if err != nil {
		if errors.Is(err, domain.ErrRunAlreadyExists) {
			writeError(w, http.StatusConflict, "run_already_exists", err.Error())
			return
		}
		h.writeStoreErr(w, "StartRun", err)
		return
	}

	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, run)
}

// ── GET /v1/reconciliation-runs/{run_id} ─────────────────────────────────────

func (h *Handler) GetRun(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "GetRun", err)
		return
	}
	setETag(w, run.Version)
	writeJSON(w, http.StatusOK, run)
}

// ── POST /v1/reconciliation-runs/{run_id}/freeze ─────────────────────────────

// FreezePopulation snapshots the current statement lines for the run.
// Transitions run DRAFT→RUNNING. Idempotent: re-freeze returns the existing
// population unchanged.
func (h *Handler) FreezePopulation(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	// Freezing decides which population will be certified, so it is a
	// preparation command and is authorized as one (BANKREC_RUN), against
	// the run's own legal entity rather than a caller-supplied value.
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "FreezePopulation/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// BR-02a: freeze BOTH sides. An already-frozen run returns its population
	// unchanged (idempotent retry), with no ledger read. Otherwise the BOOK
	// side is read from general-ledger-svc first (an HTTP call is never made
	// inside a database transaction) for the cash account the run resolves
	// to, then frozen with the bank side; the store re-checks that account.
	//
	// BR-11b: in bnk03 mode the BANK side is read from BNK-03 too, and the run
	// must name its cash account (no register lines exist to derive it from).
	var book *domain.BookPopulation
	var bank *domain.BankPopulation
	if run.PopulationID == nil {
		if h.book == nil {
			h.log.Error("FreezePopulation: book source not configured; failing closed")
			writeError(w, http.StatusServiceUnavailable, "book_source_unavailable", "the book side cannot be read")
			return
		}
		var account string
		if h.bankSideMode == domain.BankSourceBNK03 {
			if run.GLCashAccountCode == nil || *run.GLCashAccountCode == "" {
				h.writeFreezeErr(w, domain.ErrRunCashAccountUnknown)
				return
			}
			account = *run.GLCashAccountCode
			if h.bank == nil {
				h.log.Error("FreezePopulation: bnk03 mode but no bank source configured; failing closed")
				writeError(w, http.StatusServiceUnavailable, "bank_source_unavailable", "the bank side cannot be read")
				return
			}
			b, err := h.bank.Fetch(r.Context(), bankpop.Query{
				TenantID: tenantID, PrincipalID: principalID, LegalEntityID: run.LegalEntityID,
				BankAccountID: run.BankAccountID, StatementDate: run.StatementDate, CorrelationID: correlationID,
			})
			if err != nil {
				h.writeFreezeErr(w, err)
				return
			}
			bank = b
		} else {
			a, err := h.store.ResolveRunCashAccount(r.Context(), tenantID, runID)
			if err != nil {
				h.writeFreezeErr(w, err)
				return
			}
			account = a
		}
		var err error
		book, err = h.book.Fetch(r.Context(), bookpop.Query{
			TenantID:        tenantID,
			PrincipalID:     principalID,
			LegalEntityID:   run.LegalEntityID,
			CashAccountCode: account,
			StatementDate:   run.StatementDate,
			CorrelationID:   correlationID,
		})
		if err != nil {
			h.writeFreezeErr(w, err)
			return
		}
		// BR-02b: a BNK-03 bank side comes with the statement's balances, so
		// the book side brings the cash account's balance at the statement
		// date: the two figures the balance proof compares. Legacy mode has
		// no statement balances, so nothing to compare and nothing is read.
		if bank != nil {
			if h.bookBal == nil {
				h.log.Error("FreezePopulation: bnk03 mode but no book balance source configured; failing closed")
				writeError(w, http.StatusServiceUnavailable, "book_source_unavailable", "the book balance cannot be read")
				return
			}
			bal, err := h.bookBal.FetchBalance(r.Context(), bookpop.BalanceQuery{
				TenantID: tenantID, PrincipalID: principalID, LegalEntityID: run.LegalEntityID,
				CashAccountCode: account, AsOf: run.StatementDate, CorrelationID: correlationID,
			})
			if err != nil {
				h.writeFreezeErr(w, err)
				return
			}
			withBalance := *book
			withBalance.Balance = bal
			book = &withBalance
		}
	}

	pop, created, err := h.store.FreezePopulation(r.Context(), tenantID, runID, principalID, correlationID, book, bank)
	if err != nil {
		h.writeFreezeErr(w, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	h.setRunETag(w, r, tenantID, runID)
	writeJSON(w, status, pop)
}

// setRunETag sets the run's current version as the ETag of a command response (best effort: a failed read just
// leaves the header off, and the client takes the ETag from the next GET).
func (h *Handler) setRunETag(w http.ResponseWriter, r *http.Request, tenantID, runID string) {
	if run, err := h.store.GetRun(r.Context(), tenantID, runID); err == nil && run != nil {
		setETag(w, run.Version)
	}
}

// writeFreezeErr maps a freeze failure. The BOOK side fails closed: an
// unreadable or untrustworthy ledger population is 503/502, a ledger refusal
// of the freezing principal is 403, and a run whose cash account is unknown
// or contested is 422/409.
func (h *Handler) writeFreezeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrRunNotFound):
		writeError(w, http.StatusNotFound, "run_not_found", "")
	case errors.Is(err, domain.ErrRunInvalidTransition):
		writeError(w, http.StatusConflict, "run_invalid_transition", err.Error())
	case errors.Is(err, domain.ErrRunCashAccountUnknown):
		writeError(w, http.StatusUnprocessableEntity, "cash_account_unknown", err.Error())
	case errors.Is(err, domain.ErrCashAccountConflict):
		writeError(w, http.StatusConflict, "cash_account_conflict", err.Error())
	// BR-11b: the BANK side (BNK-03 statement rules, then the source itself).
	case errors.Is(err, domain.ErrStatementMissing):
		writeError(w, http.StatusUnprocessableEntity, "statement_missing", err.Error())
	case errors.Is(err, domain.ErrStatementNotAccepted):
		writeError(w, http.StatusConflict, "statement_not_accepted", err.Error())
	case errors.Is(err, domain.ErrStatementAmbiguous):
		writeError(w, http.StatusConflict, "statement_ambiguous", err.Error())
	case errors.Is(err, domain.ErrBankProjectionConflict):
		h.log.Error("FreezePopulation: projected line differs from BNK-03", zap.Error(err))
		writeError(w, http.StatusConflict, "bank_projection_conflict", err.Error())
	case errors.Is(err, domain.ErrBankSourceForbidden):
		writeError(w, http.StatusForbidden, "bank_source_forbidden", err.Error())
	case errors.Is(err, domain.ErrBankSourceInconsistent):
		h.log.Error("FreezePopulation: bank population inconsistent; failing closed", zap.Error(err))
		writeError(w, http.StatusBadGateway, "bank_source_inconsistent", err.Error())
	case errors.Is(err, domain.ErrBankSourceUnavailable):
		h.log.Error("FreezePopulation: bank population unavailable; failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "bank_source_unavailable", "")
	case errors.Is(err, domain.ErrBookSourceForbidden):
		writeError(w, http.StatusForbidden, "book_source_forbidden", err.Error())
	case errors.Is(err, domain.ErrBookSourceInconsistent):
		h.log.Error("FreezePopulation: book population inconsistent; failing closed", zap.Error(err))
		writeError(w, http.StatusBadGateway, "book_source_inconsistent", err.Error())
	case errors.Is(err, domain.ErrBookSourceUnavailable):
		h.log.Error("FreezePopulation: book population unavailable; failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "book_source_unavailable", "")
	default:
		h.writeStoreErr(w, "FreezePopulation", err)
	}
}

// ── GET /v1/reconciliation-runs/{run_id}/population ──────────────────────────

// GetRunBalanceProof is the run's balance proof as it stands now (BR-02b):
// the statement closing balance, the book cash balance at the statement date,
// the open approved reconciling items and the unexplained difference, with
// the result CertifyRun would apply. NOT_EVALUATED before the freeze.
func (h *Handler) GetRunBalanceProof(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	proof, err := h.store.GetBalanceProof(r.Context(), tenantID, chi.URLParam(r, "run_id"))
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "GetRunBalanceProof", err)
		return
	}
	writeJSON(w, http.StatusOK, proof)
}

// GET /v1/reconciliation-runs/{run_id}/certificate-manifest (BR-17e): the stored evidence the run's certificate
// was issued on. manifest_text is the exact canonical JSON that was hashed; a client verifies manifest_sha256 by
// hashing it as UTF-8.
func (h *Handler) GetCertificateManifest(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	m, err := h.store.GetCertificateManifest(r.Context(), tenantID, chi.URLParam(r, "run_id"))
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrCertificateManifestNotFound):
			writeError(w, http.StatusNotFound, "certificate_manifest_not_found", err.Error())
		case errors.Is(err, domain.ErrCertificateManifestCorrupt):
			h.log.Error("GetCertificateManifest: stored manifest does not match its digest", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "certificate_manifest_corrupt", "")
		default:
			h.writeStoreErr(w, "GetCertificateManifest", err)
		}
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// GET /v1/reconciliation-runs/{run_id}/certification-attestation (D1.6): who certified, when, on what basis (a verified fingerprint
// or none), and the manifest it matched. A certificate issued before D1.6 has none (404).
func (h *Handler) GetCertificationAttestation(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	a, err := h.store.GetCertificationAttestation(r.Context(), tenantID, chi.URLParam(r, "run_id"))
	if err != nil {
		if errors.Is(err, domain.ErrCertificationAttestationNotFound) {
			writeError(w, http.StatusNotFound, "certification_attestation_not_found", err.Error())
			return
		}
		h.writeStoreErr(w, "GetCertificationAttestation", err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h *Handler) GetRunPopulation(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "GetRunPopulation", err)
		return
	}
	if run.PopulationID == nil {
		writeError(w, http.StatusNotFound, "population_not_frozen", "population has not been frozen for this run")
		return
	}
	pop, err := h.store.GetPopulation(r.Context(), tenantID, *run.PopulationID)
	if err != nil {
		if errors.Is(err, domain.ErrPopulationNotFound) {
			writeError(w, http.StatusNotFound, "population_not_found", "")
			return
		}
		h.writeStoreErr(w, "GetPopulation", err)
		return
	}
	writeJSON(w, http.StatusOK, pop)
}

// ── POST /v1/reconciliation-runs/{run_id}/certify ────────────────────────────

func (h *Handler) CertifyRun(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	// Load run for authz check.
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "CertifyRun/GetRun", err)
		return
	}
	// BR-17j: certification is a material action, so the PDP decision it relied on is captured for the evidence
	// (decision id, policy set version, obligations, expiry). A client that cannot return the decision (a test
	// double) falls back to the plain check and the certificate records that no decision was captured.
	authCtx, err := h.authorizeMaterial(r.Context(), principalID, run.LegalEntityID, actionCertify)
	if err != nil {
		if errors.Is(err, domain.ErrUnmetObligation) {
			writeError(w, http.StatusForbidden, "unmet_authorization_obligation", err.Error())
			return
		}
		h.writeAuthzErr(w, err)
		return
	}
	// BR-04a: the matching engine's service identity is not an authorized
	// owner and never certifies, whatever it has been granted. Refused here
	// before any other work, and again in the store.
	if h.engineIdentity != "" && principalID == h.engineIdentity {
		writeError(w, http.StatusForbidden, "engine_identity_cannot_certify", domain.ErrRunSelfCertificationForbidden.Error())
		return
	}

	// Wave 13: the doc's own SoD rule — "closed-period/control exceptions
	// need authorized remediation" — certification must fail closed on a
	// CLOSED/LOCKED period or an unreachable/ambiguous financial-close-svc
	// response, never default to "assume open."
	if err := h.checkPeriodOpenForCertification(r.Context(), tenantID, run); err != nil {
		switch {
		case errors.Is(err, domain.ErrPeriodLocked):
			writeError(w, http.StatusConflict, "period_locked", err.Error())
		case errors.Is(err, domain.ErrCloseServiceUnavailable):
			writeError(w, http.StatusServiceUnavailable, "close_service_unavailable", err.Error())
		default:
			h.writeStoreErr(w, "CertifyRun/CheckPeriodOpen", err)
		}
		return
	}

	// BR-13 D1: the digest the certifier reviewed (from the certification preview), if they sent one. An empty body
	// is accepted (a deployment that does not yet require the fingerprint); an unreadable one is a 400.
	certCtx := authCtx
	var periodGrantID string
	if r.Body != nil && r.ContentLength != 0 {
		var body struct {
			ProtectedFingerprint string `json:"protected_fingerprint"`
			PeriodGrantID        string `json:"period_grant_id"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		if body.ProtectedFingerprint != "" {
			certCtx = domain.WithProtectedFingerprint(certCtx, strings.ToLower(strings.TrimSpace(body.ProtectedFingerprint)))
		}
		periodGrantID = strings.TrimSpace(body.PeriodGrantID)
	}

	// BR-17h, CTO directive D3.2: a governed successor is certified only under a FRESH period authorization, a
	// second single-use close-service grant scoped to the successor run. Fails closed.
	certCtx, ok = h.authorizeSuccessorCertification(w, certCtx, tenantID, run, periodGrantID)
	if !ok {
		return
	}

	cert, created, err := h.store.CertifyRun(certCtx, tenantID, runID, principalID, correlationID)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrFingerprintMismatch):
			writeError(w, http.StatusPreconditionFailed, "fingerprint_mismatch", err.Error())
		case errors.Is(err, domain.ErrSuccessorCertificationNeedsGrant):
			writeError(w, http.StatusBadRequest, "period_grant_id_required", err.Error())
		case errors.Is(err, domain.ErrAuthorityDecisionExpired):
			writeError(w, http.StatusForbidden, "authority_decision_expired", err.Error())
		case errors.Is(err, domain.ErrUnmetObligation):
			writeError(w, http.StatusForbidden, "unmet_authorization_obligation", err.Error())
		case errors.Is(err, domain.ErrFingerprintRequired):
			writeError(w, http.StatusPreconditionRequired, "fingerprint_required", err.Error())
		case errors.Is(err, domain.ErrRunNotFound):
			writeError(w, http.StatusNotFound, "run_not_found", "")
		case errors.Is(err, domain.ErrRunSuperseded):
			writeError(w, http.StatusConflict, "run_superseded", err.Error())
		case errors.Is(err, domain.ErrRunPopulationNotFrozen):
			writeError(w, http.StatusConflict, "population_not_frozen", err.Error())
		case errors.Is(err, domain.ErrBookPopulationRequired):
			writeError(w, http.StatusConflict, "book_population_required", err.Error())
		case errors.Is(err, domain.ErrRunInvalidTransition):
			writeError(w, http.StatusConflict, "run_invalid_transition", err.Error())
		case errors.Is(err, domain.ErrReconcilingItemsPending):
			writeError(w, http.StatusUnprocessableEntity, "reconciling_items_pending", err.Error())
		case errors.Is(err, domain.ErrPredecessorChainIncomplete):
			writeError(w, http.StatusUnprocessableEntity, "predecessor_chain_incomplete", err.Error())
		case errors.Is(err, domain.ErrMaterialResidualBlocked):
			writeError(w, http.StatusUnprocessableEntity, "material_residual_blocked", err.Error())
		case errors.Is(err, domain.ErrUnresolvedExposureUnassessable):
			writeError(w, http.StatusUnprocessableEntity, "unresolved_exposure_unassessable", err.Error())
		case errors.Is(err, domain.ErrRunSelfCertificationForbidden):
			writeError(w, http.StatusConflict, "self_certification_forbidden", err.Error())
		// BR-02b: the balance proof (ZS-CONTROL-001 §14).
		case errors.Is(err, domain.ErrBalanceUnexplainedDifference):
			writeError(w, http.StatusUnprocessableEntity, "balance_unexplained_difference", err.Error())
		case errors.Is(err, domain.ErrBalanceNotProven):
			writeError(w, http.StatusUnprocessableEntity, "balance_not_proven", err.Error())
		default:
			h.writeStoreErr(w, "CertifyRun", err)
		}
		return
	}

	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	h.setRunETag(w, r, tenantID, runID)
	writeJSON(w, status, cert)
}

// GET /v1/reconciliation-runs/{run_id}/certification-preview (BR-13, D1): what certifying the run would certify, from
// one consistent snapshot, computed by the same code that certifies. The ETag header is the run version to send as
// If-Match; protected_fingerprint goes in the certify body. Nothing is written and no lock is taken.
func (h *Handler) GetCertificationPreview(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "GetCertificationPreview/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionCertify); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	preview, err := h.store.PreviewCertification(r.Context(), tenantID, runID, principalID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "GetCertificationPreview", err)
		return
	}
	setETag(w, preview.RunVersion)
	writeJSON(w, http.StatusOK, preview)
}

// checkPeriodOpenForCertification derives the doc-standard "YYYY-MM"
// period_name from the run's own statement_date (not "now" — the period
// being certified is the one the statement belongs to) and asks
// financial-close-svc whether it's open. A closeClient that isn't
// configured (nil) fails closed, same as an unreachable one — there is
// no honest "skip the check" default for a financial control gate.
func (h *Handler) checkPeriodOpenForCertification(ctx context.Context, tenantID string, run *domain.ReconciliationRun) error {
	if h.closeClient == nil {
		h.log.Error("CertifyRun: financial-close-svc client not configured — failing closed")
		return domain.ErrCloseServiceUnavailable
	}
	statementDate, err := time.Parse("2006-01-02", run.StatementDate)
	if err != nil {
		h.log.Error("CertifyRun: run's statement_date did not parse — failing closed", zap.String("statement_date", run.StatementDate), zap.Error(err))
		return domain.ErrCloseServiceUnavailable
	}
	periodName := statementDate.Format("2006-01")
	return h.closeClient.CheckPeriodOpen(ctx, tenantID, run.LegalEntityID, periodName)
}

// ── POST /v1/reconciliation-runs/{run_id}/reperform ──────────────────────────

// ReperformRun supersedes the existing run (preserving it and its certificate)
// and creates a new DRAFT run for the same account+date. The caller is
// expected to freeze the new run's population and re-run matching.
func (h *Handler) ReperformRun(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	correlationID := r.Header.Get("X-Correlation-ID")

	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "ReperformRun/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// CTO directive D3.5: with the governed supersession on, every state-changing reperformance needs authoritative open-period
	// validation, failing closed (a locked period, or a close service that cannot answer, refuses). A CERTIFIED run is handled by
	// the store below (it refuses the plain route and points at the governed request), so it is not period-checked here.
	if h.supersession != nil && run.Status != domain.RunStatusCertified {
		if err := h.checkPeriodOpenForCertification(r.Context(), tenantID, run); err != nil {
			switch {
			case errors.Is(err, domain.ErrPeriodLocked):
				writeError(w, http.StatusConflict, "period_locked", err.Error())
			case errors.Is(err, domain.ErrCloseServiceUnavailable):
				writeError(w, http.StatusServiceUnavailable, "close_service_unavailable", err.Error())
			default:
				h.writeStoreErr(w, "ReperformRun/CheckPeriodOpen", err)
			}
			return
		}
	}

	newRun, err := h.store.SupersedeRun(r.Context(), tenantID, runID, principalID, correlationID)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrRunNotFound):
			writeError(w, http.StatusNotFound, "run_not_found", "")
		case errors.Is(err, domain.ErrRunSuperseded):
			writeError(w, http.StatusConflict, "run_superseded", "run is already superseded; use the current run")
		case errors.Is(err, domain.ErrSupersedeRequiresGovernance):
			writeError(w, http.StatusConflict, "supersession_requires_governed_request", err.Error())
		case errors.Is(err, domain.ErrRunInvalidTransition):
			writeError(w, http.StatusConflict, "run_invalid_transition", "a FAILED run is not live, so there is nothing to supersede; start a new run")
		case errors.Is(err, domain.ErrRunAlreadyExists):
			writeError(w, http.StatusConflict, "run_already_exists", err.Error())
		default:
			h.writeStoreErr(w, "ReperformRun", err)
		}
		return
	}

	setETag(w, newRun.Version)
	writeJSON(w, http.StatusCreated, newRun)
}

// ── POST /v1/reconciliation-runs/{run_id}/auto-match ─────────────────────────
//
// RunAutomaticMatching is BNK-05's batch matcher: for each caller-supplied
// candidate it runs the exact same deterministic verification as the
// manual single-actor match path (verifyJournalMatches /
// verifyCanonicalMatch) and, only on a pass, applies the match directly —
// no separate propose/confirm step, because the "checker" here is the
// independent cross-service verification against general-ledger-svc or
// banking-connector-svc, not a second human's judgment call.
//
// Every candidate is checked against ListUnmatchedLinesInPopulation
// first — a statement_line_id that isn't a genuinely UNMATCHED line in
// THIS run's frozen population is skipped with a reason, never matched,
// even if it exists and is UNMATCHED elsewhere. One candidate failing
// verification or already being resolved never aborts the batch; every
// candidate gets its own result.
func (h *Handler) RunAutomaticMatching(w http.ResponseWriter, r *http.Request) {
	var req domain.RunAutomaticMatchingRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")

	run, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "RunAutomaticMatching/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, run.LegalEntityID, actionMatch); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if run.PopulationID == nil {
		writeError(w, http.StatusConflict, "population_not_frozen", domain.ErrRunPopulationNotFrozen.Error())
		return
	}
	// BR-04a: this endpoint takes caller-chosen candidates and records them as
	// the caller's own direct matches, under no rule. A run pinned to matching
	// rules is matched only by the pinned workflow, so it is refused here; an
	// unpinned (legacy) run keeps the old behaviour. Fails closed if the pin
	// cannot be read.
	if h.rules != nil {
		if _, err := h.rules.GetRunMatchingPin(r.Context(), tenantID, runID); err == nil {
			writeError(w, http.StatusConflict, "run_pinned_to_matching_rules",
				"this run is pinned to matching rules; caller-supplied candidates cannot bypass them")
			return
		} else if !errors.Is(err, domain.ErrRunMatchingRulesNotPinned) {
			h.writeStoreErr(w, "RunAutomaticMatching/GetRunMatchingPin", err)
			return
		}
	}

	unmatched, err := h.store.ListUnmatchedLinesInPopulation(r.Context(), tenantID, *run.PopulationID)
	if err != nil {
		h.writeStoreErr(w, "RunAutomaticMatching/ListUnmatchedLinesInPopulation", err)
		return
	}
	byLineID := make(map[string]domain.StatementLine, len(unmatched))
	for _, l := range unmatched {
		byLineID[l.StatementLineID] = l
	}

	resp := domain.RunAutomaticMatchingResponse{RunID: runID}
	batch, batched := domain.BatchClaimFrom(r.Context())
	if batched {
		resp.OperationID = operationID(tenantID, batch)
	}
	for _, c := range req.Candidates {
		result := domain.AutoMatchResult{StatementLineID: c.StatementLineID}

		// D7: every candidate is its own idempotent command under a key derived from the batch's key, so a retried or
		// resumed batch replays what it already applied and decides only what is left, and two batches racing for the
		// same line cannot both allocate it (the database's exclusivity decides).
		cctx := r.Context()
		var cclaim domain.IdempotencyClaim
		if batched {
			cclaim = candidateClaim(batch, c)
			if rec, err := h.store.LookupCommand(r.Context(), tenantID, cclaim); err != nil {
				result.Reason, result.Retryable = "could not establish replay protection: "+err.Error(), true
				resp.SkippedCount++
				resp.Incomplete = true
				resp.Results = append(resp.Results, result)
				continue
			} else if rec != nil {
				result.Matched, result.Replayed = true, true
				resp.MatchedCount++
				resp.Results = append(resp.Results, result)
				continue
			}
			cctx = domain.WithIdempotency(r.Context(), cclaim)
		}

		l, inPopulation := byLineID[c.StatementLineID]
		switch {
		case !inPopulation:
			result.Reason = "not an UNMATCHED line in this run's frozen population"
		case c.JournalID == "" && c.TransactionID == "":
			result.Reason = "missing journal_id or transaction_id"
		case c.TransactionID != "":
			if h.banking == nil {
				result.Reason = "banking connector integration not configured"
				break
			}
			if err := h.verifyCanonicalMatch(r.Context(), l, principalID, c.TransactionID); err != nil {
				result.Reason, result.Retryable = err.Error(), !finalVerificationRefusal(err)
				break
			}
			if err := h.store.MatchStatementLineWithCanonical(cctx, tenantID, c.StatementLineID, c.TransactionID, principalID); err != nil {
				if !h.settleCandidate(&result, err) {
					break
				}
			}
			l.Status = domain.StatementLineStatusMatched
			l.MatchedTransactionID = &c.TransactionID
			l.MatchedByPrincipalID = &principalID
			result.Matched = true
		default:
			if err := h.verifyJournalMatches(r.Context(), l, c.JournalID); err != nil {
				result.Reason, result.Retryable = err.Error(), !finalVerificationRefusal(err)
				break
			}
			if err := h.store.MatchStatementLine(cctx, tenantID, c.StatementLineID, c.JournalID, principalID); err != nil {
				if !h.settleCandidate(&result, err) {
					break
				}
			}
			l.Status = domain.StatementLineStatusMatched
			l.MatchedJournalID = &c.JournalID
			l.MatchedByPrincipalID = &principalID
			result.Matched = true
		}

		if result.Matched {
			resp.MatchedCount++
		} else {
			resp.SkippedCount++
			h.log.Info("RunAutomaticMatching: candidate skipped",
				zap.String("run_id", runID), zap.String("statement_line_id", c.StatementLineID), zap.String("reason", result.Reason))
		}
		if result.Retryable {
			resp.Incomplete = true
		}
		resp.Results = append(resp.Results, result)
	}

	// D7: a batch with nothing left undecided is recorded as one result under its key; a batch with a candidate that
	// could not be decided (a dependency was down) is returned but not recorded, so the same key finishes it.
	if batched && !resp.Incomplete {
		if err := h.store.RecordCommandResult(r.Context(), tenantID, batch, http.StatusOK, resp); err != nil {
			h.writeStoreErr(w, "RunAutomaticMatching/RecordCommandResult", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// settleCandidate interprets a store error from a candidate's match command. A replay (the key already completed:
// an earlier attempt applied it) counts as matched and allocates nothing; a business refusal is a final skip;
// anything else (the database is busy or down) leaves the candidate undecided and retryable. It reports whether the
// candidate matched.
func (h *Handler) settleCandidate(result *domain.AutoMatchResult, err error) bool {
	if _, ok := domain.AsReplay(err); ok {
		result.Replayed = true
		return true
	}
	result.Reason = err.Error()
	result.Retryable = !domain.IsDomainError(err) || errors.Is(err, domain.ErrReconciliationBusy)
	return false
}

// finalVerificationRefusal: the independent verification answered "no" (a business refusal), as opposed to being
// unable to answer (an outage), which the batch must not record as a decision.
func finalVerificationRefusal(err error) bool {
	return errors.Is(err, domain.ErrCashAccountUnknown) || errors.Is(err, domain.ErrLedgerVerificationFailed) ||
		errors.Is(err, domain.ErrCanonicalTransactionNotFound) || errors.Is(err, domain.ErrCanonicalVerificationFailed)
}

// operationID is the batch's deterministic identity.
func operationID(tenantID string, c domain.IdempotencyClaim) string {
	sum := sha256.Sum256([]byte(tenantID + "\x00" + c.PrincipalID + "\x00" + c.RouteTemplate + "\x00" + c.Key))
	return hex.EncodeToString(sum[:])
}

// candidateClaim derives a candidate's own claim from the batch's: its key is a digest of the batch key, the line and
// the candidate's content, so the same candidate in a retried batch finds its earlier result, and a different
// counterpart for the same line is a different command.
func candidateClaim(batch domain.IdempotencyClaim, c domain.AutoMatchCandidate) domain.IdempotencyClaim {
	content := sha256.Sum256([]byte(c.StatementLineID + "\x00" + c.JournalID + "\x00" + c.TransactionID))
	keySum := sha256.Sum256([]byte(batch.Key + "\x00" + hex.EncodeToString(content[:])))
	return domain.IdempotencyClaim{
		PrincipalID:   batch.PrincipalID,
		RouteTemplate: batch.RouteTemplate + "#candidate",
		Key:           "am:" + hex.EncodeToString(keySum[:]),
		RequestHash:   hex.EncodeToString(content[:]),
	}
}

// ── POST /v1/reconciliation-runs/{run_id}/bind-policy ────────────────────────

func (h *Handler) BindPolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PolicyID string `json:"policy_id"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	runID := chi.URLParam(r, "run_id")
	if req.PolicyID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "policy_id")
		return
	}

	// Binding a policy pins the thresholds the run will be certified
	// against, so it is a run command, not an unauthenticated preference
	// update. Authorize against the run's entity before the store sees it.
	existing, err := h.store.GetRun(r.Context(), tenantID, runID)
	if err != nil {
		if errors.Is(err, domain.ErrRunNotFound) {
			writeError(w, http.StatusNotFound, "run_not_found", "")
			return
		}
		h.writeStoreErr(w, "BindPolicy/GetRun", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	run, err := h.store.BindPolicy(r.Context(), tenantID, runID, req.PolicyID)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrRunNotFound):
			writeError(w, http.StatusNotFound, "run_not_found", "")
		case errors.Is(err, domain.ErrPolicyNotFound):
			writeError(w, http.StatusNotFound, "policy_not_found", "")
		case errors.Is(err, domain.ErrRunInvalidTransition), errors.Is(err, domain.ErrRunPolicyFrozen):
			writeError(w, http.StatusConflict, "run_invalid_transition", "run must be in DRAFT status to bind a policy")
		default:
			h.writeStoreErr(w, "BindPolicy", err)
		}
		return
	}
	setETag(w, run.Version)
	writeJSON(w, http.StatusOK, run)
}

// ── POST /v1/reconciliation-policies ─────────────────────────────────────────

func (h *Handler) CreatePolicy(w http.ResponseWriter, r *http.Request) {
	var req domain.CreatePolicyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionRun); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if req.LegalEntityID == "" || req.EffectiveFrom == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id, effective_from are required")
		return
	}
	pol, err := h.store.CreatePolicy(r.Context(), tenantID, req, principalID)
	if err != nil {
		if errors.Is(err, domain.ErrPolicyWouldWidenActiveRun) {
			writeError(w, http.StatusConflict, "policy_would_widen_active_run", err.Error())
			return
		}
		h.writeStoreErr(w, "CreatePolicy", err)
		return
	}
	writeJSON(w, http.StatusCreated, pol)
}

// ── GET /v1/reconciliation-policies/current ───────────────────────────────────

func (h *Handler) GetCurrentPolicy(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id query param required")
		return
	}
	pol, err := h.store.GetCurrentPolicy(r.Context(), tenantID, legalEntityID)
	if err != nil {
		if errors.Is(err, domain.ErrPolicyNotFound) {
			writeError(w, http.StatusNotFound, "policy_not_found", "")
			return
		}
		h.writeStoreErr(w, "GetCurrentPolicy", err)
		return
	}
	writeJSON(w, http.StatusOK, pol)
}

// GetPeriodReconciliationStatus — GET /v1/reconciliation-runs/period-status
// ?legal_entity_id=&period_start=YYYY-MM-DD&period_end=YYYY-MM-DD
//
// Per bank account of the entity: the latest certified run with a statement
// date in the period, and the latest run of any status. Period close reads it
// to decide whether cash is reconciled (ACC-14 "bank recon"; ZS-CONTROL-001
// §22 "Bank reconciliations complete for material accounts").
func (h *Handler) GetPeriodReconciliationStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entity := strings.TrimSpace(q.Get("legal_entity_id"))
	start, end := q.Get("period_start"), q.Get("period_end")
	if _, err := uuid.Parse(entity); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", "legal_entity_id must be a UUID")
		return
	}
	startDate, err1 := time.Parse("2006-01-02", start)
	endDate, err2 := time.Parse("2006-01-02", end)
	if err1 != nil || err2 != nil || endDate.Before(startDate) {
		writeError(w, http.StatusBadRequest, "invalid_field", "period_start and period_end are required as YYYY-MM-DD, with period_end not before period_start")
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
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionRead); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	accounts, err := h.store.PeriodReconciliationStatus(r.Context(), tenantID, entity, start, end)
	if err != nil {
		h.writeStoreErr(w, "PeriodReconciliationStatus", err)
		return
	}
	if accounts == nil {
		accounts = []domain.AccountReconciliationStatus{}
	}
	writeJSON(w, http.StatusOK, domain.PeriodReconciliationStatus{
		LegalEntityID: entity, PeriodStart: start, PeriodEnd: end, Accounts: accounts,
	})
}

// authorizeMaterial checks a material action (certify, supersession request/approve/execute) and, when the
// authorization client can return it, attaches the PDP decision to the context for the store to record. Obligations this service cannot satisfy refuse the action
// (a PEP never downgrades an obligation).
func (h *Handler) authorizeMaterial(ctx context.Context, principalID, legalEntityID, action string) (context.Context, error) {
	if d, ok := h.authz.(authz.Decider); ok {
		dec, err := d.Decide(ctx, principalID, legalEntityID, action)
		if err != nil {
			return ctx, err
		}
		if err := dec.CheckObligations(); err != nil {
			return ctx, err
		}
		return domain.WithAuthorityDecision(ctx, dec), nil
	}
	return ctx, h.authz.CheckAllowed(ctx, principalID, legalEntityID, action)
}

// GET /v1/reconciliation-runs/{run_id}/certificate-authority (BR-17j): the authority and segregation-of-duties
// evidence a certificate was issued under.
func (h *Handler) GetCertificateAuthority(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	reader, ok := h.store.(interface {
		GetCertificateAuthority(ctx context.Context, tenantID, runID string) (*domain.CertificateAuthorityEvidence, error)
	})
	if !ok {
		writeError(w, http.StatusNotFound, "certificate_authority_not_found", "")
		return
	}
	ev, err := reader.GetCertificateAuthority(r.Context(), tenantID, chi.URLParam(r, "run_id"))
	if err != nil {
		if errors.Is(err, domain.ErrCertificateAuthorityNotFound) {
			writeError(w, http.StatusNotFound, "certificate_authority_not_found", err.Error())
			return
		}
		h.writeStoreErr(w, "GetCertificateAuthority", err)
		return
	}
	writeJSON(w, http.StatusOK, ev)
}

// authorizeSuccessorCertification consumes the close service's grant when run is the successor of an executed governed
// supersession. The consumer request id is derived from the supersession request, so a retry after a failed certify
// (a stale fingerprint, say) replays the same consumption instead of needing a new grant. A run that is not a
// governed successor, an already certified run (an idempotent replay), or a deployment without the feature, is
// untouched. On refusal it has already written the response and returns ok=false.
func (h *Handler) authorizeSuccessorCertification(w http.ResponseWriter, ctx context.Context, tenantID string, run *domain.ReconciliationRun, grantID string) (context.Context, bool) {
	if h.supersession == nil || run.Status == domain.RunStatusCertified {
		return ctx, true
	}
	q, err := h.supersession.GovernedSuccessorOf(ctx, tenantID, run.RunID)
	if err != nil {
		h.writeSupersessionErr(w, "CertifyRun/GovernedSuccessorOf", err)
		return ctx, false
	}
	if q == nil {
		return ctx, true
	}
	if grantID == "" {
		writeError(w, http.StatusBadRequest, "period_grant_id_required", domain.ErrSuccessorCertificationNeedsGrant.Error())
		return ctx, false
	}
	if h.periodAuth == nil {
		h.log.Error("CertifyRun: no period authorizer configured for a governed successor - failing closed")
		h.writeSupersessionErr(w, "CertifyRun", domain.ErrPeriodAuthorizationUnavailable)
		return ctx, false
	}
	approvedBy := ""
	if q.DecidedBy != nil {
		approvedBy = *q.DecidedBy
	}
	grant, err := h.periodAuth.Consume(ctx, domain.PeriodAuthorizationScope{
		TenantID: tenantID, LegalEntityID: run.LegalEntityID, BankAccountID: run.BankAccountID,
		StatementDate: run.StatementDate, RunID: run.RunID, RequestID: q.RequestID + ":certify", GrantID: grantID,
		RequestedBy: q.RequestedBy, ApprovedBy: approvedBy,
	})
	if err != nil {
		if !errors.Is(err, domain.ErrPeriodAuthorizationDenied) {
			h.log.Error("CertifyRun: period authorization failed - failing closed", zap.Error(err))
			err = domain.ErrPeriodAuthorizationUnavailable
		}
		h.writeSupersessionErr(w, "CertifyRun", err)
		return ctx, false
	}
	return domain.WithPeriodAuthorization(ctx, grant), true
}
