package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/events"
)

// SignerCheck is what authorization-svc is asked about one signature.
type SignerCheck struct {
	Action        string
	ResourceOwner string // the run's preparer: the own-object rule, including delegated paths
	Amount        string
	Currency      string
	AuthorityType string
	PreparerID    string
	RequestorID   string
}

// SignerDecision is authorization-svc's answer, kept on the receipt.
type SignerDecision struct {
	Outcome          string // GRANTED | DENIED | STEP_UP
	Basis            string
	AccessDecisionID string
	PolicySetVersion string
	ReasonCodes      []string
}

// SignerAuthorizer decides a signature (grant, delegation, authority limit, SoD).
type SignerAuthorizer interface {
	DecideSigner(ctx context.Context, principalID, legalEntityID string, c SignerCheck) (*SignerDecision, error)
}

// RunApprovalStore is the store surface run approval needs.
type RunApprovalStore interface {
	GetPayrollRun(ctx context.Context, id string) (*domain.PayrollRun, error)
	GetRunApprovals(ctx context.Context, runID string) (*domain.RunApprovals, error)
	FindRunApprovalByKey(ctx context.Context, runID, key string) (*domain.RunApprovalReceipt, error)
	RecordRunApproval(ctx context.Context, rc domain.RunApprovalReceipt, ev func(domain.RunApprovalReceipt, *domain.RunApprovals) (domain.OutboxEvent, error)) (*domain.RunApprovalReceipt, *domain.RunApprovals, bool, error)
}

type RunApprovalHandler struct {
	store  RunApprovalStore
	authz  AuthZClient
	signer SignerAuthorizer
	log    *zap.Logger
}

func NewRunApproval(st RunApprovalStore, authz AuthZClient, signer SignerAuthorizer, log *zap.Logger) *RunApprovalHandler {
	return &RunApprovalHandler{store: st, authz: authz, signer: signer, log: log}
}

func RegisterRunApprovalRoutes(r chi.Router, h *RunApprovalHandler) {
	r.Post("/v1/payroll/runs/{run_id}/approval", h.Approve)
	r.Get("/v1/payroll/runs/{run_id}/approvals", h.List)
}

type approvalResponse struct {
	Receipt   *domain.RunApprovalReceipt `json:"receipt"`
	Approvals *domain.RunApprovals       `json:"approvals"`
	Replayed  bool                       `json:"replayed"`
}

const approvalsNote = "Independent signers approve the exact calculation snapshot. Recalculating voids earlier signatures; they stay on record. Who may sign and for how much is decided by authorization-svc (authority limits and delegations)."

func (h *RunApprovalHandler) loadRun(w http.ResponseWriter, r *http.Request) (*domain.PayrollRun, string, bool) {
	principal := strings.TrimSpace(r.Header.Get("X-Principal-Id"))
	if principal == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return nil, "", false
	}
	runID := chi.URLParam(r, "run_id")
	if _, err := uuid.Parse(runID); err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "run_id must be a UUID")
		return nil, "", false
	}
	run, err := h.store.GetPayrollRun(r.Context(), runID)
	if errors.Is(err, domain.ErrPayrollRunNotFound) {
		writeError(w, http.StatusNotFound, "run_not_found", "")
		return nil, "", false
	}
	if err != nil {
		h.log.Error("run approval: load run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return nil, "", false
	}
	return run, principal, true
}

// List is GET /v1/payroll/runs/{run_id}/approvals.
func (h *RunApprovalHandler) List(w http.ResponseWriter, r *http.Request) {
	run, principal, ok := h.loadRun(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, run.LegalEntityID, actionRunView); err != nil {
		h.authzErr(w, err)
		return
	}
	a, err := h.store.GetRunApprovals(r.Context(), run.RunID)
	if err != nil {
		h.storeErr(w, err)
		return
	}
	a.Note = approvalsNote
	writeJSON(w, http.StatusOK, a)
}

// Approve is POST /v1/payroll/runs/{run_id}/approval: one signer's APPROVE or REJECT of the
// run's current calculation snapshot, recorded as an append-only receipt.
func (h *RunApprovalHandler) Approve(w http.ResponseWriter, r *http.Request) {
	run, principal, ok := h.loadRun(w, r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 255 {
		writeError(w, http.StatusBadRequest, "idempotency_key_required", "Idempotency-Key is required (at most 255 characters)")
		return
	}
	var req domain.RunApprovalRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", err.Error())
		return
	}
	requestHash := domain.ApprovalRequestHash(run.RunID, principal, req)

	// AT-14: the same key and request returns the original receipt, decided once.
	if prior, err := h.store.FindRunApprovalByKey(r.Context(), run.RunID, key); err != nil {
		h.storeErr(w, err)
		return
	} else if prior != nil {
		if prior.RequestHash != requestHash || prior.ApproverID != principal {
			h.storeErr(w, domain.ErrApprovalIdempotencyReuse)
			return
		}
		a, err := h.store.GetRunApprovals(r.Context(), run.RunID)
		if err != nil {
			h.storeErr(w, err)
			return
		}
		a.Note = approvalsNote
		writeJSON(w, http.StatusOK, approvalResponse{Receipt: prior, Approvals: a, Replayed: true})
		return
	}

	state, err := h.store.GetRunApprovals(r.Context(), run.RunID)
	if err != nil {
		h.storeErr(w, err)
		return
	}
	switch {
	case state.Status != "CALCULATED":
		h.storeErr(w, domain.ErrApprovalNotAwaiting)
		return
	case state.CalculationHash == "":
		h.storeErr(w, domain.ErrApprovalNoSnapshot)
		return
	case state.CalculationHash != req.ExpectedCalculationHash:
		h.storeErr(w, domain.ErrApprovalSnapshotStale)
		return
	case principal == state.InitiatedBy || principal == state.CalculatedBy:
		// AT-13: checked here, by authorization-svc's own-object rule (delegated paths too)
		// and again by the database.
		h.storeErr(w, domain.ErrApprovalMakerChecker)
		return
	}
	if run.PaymentCurrency == nil || *run.PaymentCurrency == "" {
		h.storeErr(w, domain.ErrApprovalNoCurrency)
		return
	}
	amount := fmt.Sprintf("%.2f", run.TotalNetPay)
	preparer := state.CalculatedBy
	if preparer == "" {
		preparer = state.InitiatedBy
	}
	d, err := h.signer.DecideSigner(r.Context(), principal, run.LegalEntityID, SignerCheck{
		Action: domain.ActionRunApprove, ResourceOwner: preparer, Amount: amount, Currency: *run.PaymentCurrency,
		AuthorityType: domain.ActionRunApprove, PreparerID: state.CalculatedBy, RequestorID: state.InitiatedBy,
	})
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "authz_unavailable", "authorization-svc could not decide the signature")
		return
	}
	switch d.Outcome {
	case "GRANTED":
	case "STEP_UP":
		writeJSON(w, http.StatusForbidden, map[string]any{"error_code": "STEP_UP_REQUIRED",
			"error_message": "this signature needs a step-up authentication", "reason_codes": d.ReasonCodes, "access_decision_id": d.AccessDecisionID})
		return
	default:
		// AT-12: no grant, no authority limit, an exceeded limit or an own-object conflict.
		writeJSON(w, http.StatusForbidden, map[string]any{"error_code": "SIGNER_NOT_AUTHORIZED",
			"error_message": "not an authorized signer for this run", "decision_basis": d.Basis,
			"reason_codes": d.ReasonCodes, "access_decision_id": d.AccessDecisionID})
		return
	}

	tenant := r.Header.Get("X-Tenant-Id")
	rc := domain.RunApprovalReceipt{
		ReceiptID: uuid.NewString(), RunID: run.RunID, LegalEntityID: run.LegalEntityID,
		CalculationHash: req.ExpectedCalculationHash, Decision: req.Decision, ApproverID: principal, Reason: req.Reason,
		AmountBasis: domain.ApprovalAmountBasisNet, Amount: amount, Currency: *run.PaymentCurrency,
		AccessDecisionID: d.AccessDecisionID, DecisionBasis: d.Basis, PolicySetVersion: d.PolicySetVersion,
		PolicyVersion: req.PolicyVersion, IdempotencyKey: key, RequestHash: requestHash, CorrelationID: getCorrelationID(r),
	}
	saved, after, replayed, err := h.store.RecordRunApproval(r.Context(), rc, func(x domain.RunApprovalReceipt, a *domain.RunApprovals) (domain.OutboxEvent, error) {
		payload, err := events.BuildRunApprovalEnvelope(x, a, tenant)
		return domain.OutboxEvent{TenantID: tenant, ObjectID: x.RunID, EventType: domain.EventRunApprovalRecorded, Payload: payload}, err
	})
	if err != nil {
		h.storeErr(w, err)
		return
	}
	after.Note = approvalsNote
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, approvalResponse{Receipt: saved, Approvals: after, Replayed: replayed})
}

func (h *RunApprovalHandler) authzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrAuthorizationDenied) {
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
		return
	}
	writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
}

func (h *RunApprovalHandler) storeErr(w http.ResponseWriter, err error) {
	code, status := "", 0
	switch {
	case errors.Is(err, domain.ErrPayrollRunNotFound):
		code, status = "run_not_found", http.StatusNotFound
	case errors.Is(err, domain.ErrApprovalMakerChecker):
		code, status = "MAKER_CHECKER_CONFLICT", http.StatusForbidden
	case errors.Is(err, domain.ErrApprovalSnapshotStale):
		code, status = "STALE_CALCULATION_SNAPSHOT", http.StatusConflict
	case errors.Is(err, domain.ErrApprovalNotAwaiting), errors.Is(err, domain.ErrApprovalNoSnapshot):
		code, status = "INVALID_STATE", http.StatusConflict
	case errors.Is(err, domain.ErrApprovalAlreadySigned):
		code, status = "ALREADY_SIGNED", http.StatusConflict
	case errors.Is(err, domain.ErrApprovalIdempotencyReuse):
		code, status = "IDEMPOTENCY_KEY_REUSED", http.StatusConflict
	case errors.Is(err, domain.ErrApprovalNoCurrency):
		code, status = "PAYMENT_CURRENCY_MISSING", http.StatusUnprocessableEntity
	default:
		h.log.Error("run approval: store", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return
	}
	writeError(w, status, code, err.Error())
}
