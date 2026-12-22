package handler

// CTO directive ZS-FIN-CTO-003 Q5–Q7 (tracker TR-15b): bounded transfer fees and the fee policy register. See
// domain/r3q5_fees.go.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// Fee policy permissions (access-control-svc migration 000077): proposing is STANDARD; deciding and revoking HIGH.
const (
	actionManageFeePolicy  = "TREASURY_FEE_POLICY_MANAGE"
	actionApproveFeePolicy = "TREASURY_FEE_POLICY_APPROVE"
)

// requestedChargeBearer checks a create or amend request's charge bearer: empty is allowed while drafting (approval
// requires one); otherwise OUR, SHA or BEN. On failure it has written the answer.
func requestedChargeBearer(w http.ResponseWriter, raw string) (string, bool) {
	b := strings.ToUpper(strings.TrimSpace(raw))
	if b == "" {
		return "", true
	}
	if !domain.KnownChargeBearer(b) {
		writeError(w, http.StatusBadRequest, "invalid_charge_bearer", domain.ErrChargeBearerInvalid.Error())
		return "", false
	}
	return b, true
}

func (h *Handler) writeFeePolicyErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrFeePolicyNotFound):
		writeError(w, http.StatusNotFound, "fee_policy_not_found", err.Error())
	case errors.Is(err, domain.ErrFeePolicyNotPending):
		writeError(w, http.StatusConflict, "fee_policy_decided", err.Error())
	case errors.Is(err, domain.ErrFeePolicyNotRevocable):
		writeError(w, http.StatusConflict, "fee_policy_not_active", err.Error())
	case errors.Is(err, domain.ErrFeePolicyOverlap):
		writeError(w, http.StatusConflict, "fee_policy_overlap", err.Error())
	case errors.Is(err, domain.ErrFeePolicySelfApproval):
		writeError(w, http.StatusForbidden, "self_approval_forbidden", err.Error())
	case errors.Is(err, domain.ErrFeePolicyInvalid), errors.Is(err, domain.ErrChargeBearerInvalid):
		writeError(w, http.StatusBadRequest, "invalid_fee_policy", err.Error())
	default:
		h.log.Error("fee policy operation failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
	}
}

// ListFeePolicies handles GET /v1/treasury/fee-policies?legal_entity_id=.
func (h *Handler) ListFeePolicies(w http.ResponseWriter, r *http.Request) {
	entity := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if entity == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, err := h.store.ListFeePolicies(r.Context(), svcmiddleware.TenantFromContext(r.Context()), entity)
	if err != nil {
		h.writeFeePolicyErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// ProposeFeePolicy handles POST /v1/treasury/fee-policies (Idempotency-Key required).
func (h *Handler) ProposeFeePolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LegalEntityID   string         `json:"legal_entity_id"`
		SourceBankID    string         `json:"source_bank_identifier"`
		CurrencyCode    string         `json:"currency_code"`
		FeeCurrency     string         `json:"fee_currency"`
		AmountMin       domain.Decimal `json:"amount_min"`
		AmountMax       domain.Decimal `json:"amount_max"`
		ChargeBearer    string         `json:"charge_bearer"`
		FeeMethod       string         `json:"fee_method"`
		MaxFee          domain.Decimal `json:"max_fee"`
		EffectiveFrom   string         `json:"effective_from"`
		EffectiveTo     string         `json:"effective_to"`
		EvidenceRef     string         `json:"evidence_ref"`
		ContractRef     string         `json:"contract_ref"`
		CoveredFeeTypes string         `json:"covered_fee_types"`
		Reason          string         `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	p, err := domain.ProposeFeePolicyParams{TenantID: svcmiddleware.TenantFromContext(r.Context()), LegalEntityID: req.LegalEntityID,
		SourceBankID: req.SourceBankID, CurrencyCode: req.CurrencyCode, FeeCurrency: req.FeeCurrency, AmountMin: req.AmountMin, AmountMax: req.AmountMax,
		ChargeBearer: req.ChargeBearer, FeeMethod: req.FeeMethod, MaxFee: req.MaxFee, EffectiveFrom: req.EffectiveFrom, EffectiveTo: req.EffectiveTo,
		EvidenceRef: req.EvidenceRef, ContractRef: req.ContractRef, CoveredFeeTypes: req.CoveredFeeTypes, Reason: req.Reason,
		ProposedBy: principalID, RequestKey: r.Header.Get("Idempotency-Key")}.Validate(time.Now())
	if err != nil {
		h.writeFeePolicyErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, p.LegalEntityID, actionManageFeePolicy); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	pol, created, err := h.store.ProposeFeePolicy(r.Context(), p)
	if err != nil {
		h.writeFeePolicyErr(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, pol)
}

// ApproveFeePolicy, RejectFeePolicy and RevokeFeePolicy handle POST /v1/treasury/fee-policies/{policyID}/approve|reject|revoke.
func (h *Handler) ApproveFeePolicy(w http.ResponseWriter, r *http.Request) {
	h.decideFeePolicy(w, r, true)
}
func (h *Handler) RejectFeePolicy(w http.ResponseWriter, r *http.Request) {
	h.decideFeePolicy(w, r, false)
}

func (h *Handler) decideFeePolicy(w http.ResponseWriter, r *http.Request, approve bool) {
	var req struct {
		Note string `json:"note"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if !approve && strings.TrimSpace(req.Note) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "note (the reason for rejecting) is required")
		return
	}
	pol, principalID, ok := h.loadFeePolicyForDecision(w, r)
	if !ok {
		return
	}
	out, err := h.store.DecideFeePolicy(r.Context(), domain.DecideFeePolicyParams{TenantID: pol.TenantID, PolicyID: pol.PolicyID, DeciderID: principalID,
		Note: strings.TrimSpace(req.Note), Approve: approve})
	if err != nil {
		h.writeFeePolicyErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) RevokeFeePolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason is required")
		return
	}
	pol, principalID, ok := h.loadFeePolicyForDecision(w, r)
	if !ok {
		return
	}
	out, err := h.store.RevokeFeePolicy(r.Context(), domain.RevokeFeePolicyParams{TenantID: pol.TenantID, PolicyID: pol.PolicyID, RevokedBy: principalID, Reason: strings.TrimSpace(req.Reason)})
	if err != nil {
		h.writeFeePolicyErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) loadFeePolicyForDecision(w http.ResponseWriter, r *http.Request) (*domain.FeePolicy, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	pol, err := h.store.GetFeePolicy(r.Context(), svcmiddleware.TenantFromContext(r.Context()), chi.URLParam(r, "policyID"))
	if err != nil {
		h.writeFeePolicyErr(w, err)
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, pol.LegalEntityID, actionApproveFeePolicy); err != nil {
		h.writeAuthzErr(w, err)
		return nil, "", false
	}
	return pol, principalID, true
}
