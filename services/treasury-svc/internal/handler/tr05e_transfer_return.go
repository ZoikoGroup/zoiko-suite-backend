package handler

// Tracker TR-05e (CTO directive T10): a COMPLETED transfer's returns. BNK-07 reports the return (the payment-status
// consumer records it REPORTED); here a person records its evidence, another verifies it, or either disputes it. The
// transfer itself never changes: its net economic position is read from its verified returns.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

func (h *Handler) writeTransferReturnErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrTransferNotFound):
		writeError(w, http.StatusNotFound, "transfer_not_found", err.Error())
	case errors.Is(err, domain.ErrTransferReturnNotFound):
		writeError(w, http.StatusNotFound, "transfer_return_not_found", err.Error())
	case errors.Is(err, domain.ErrInvalidReturnTransition):
		writeError(w, http.StatusConflict, "invalid_transition", err.Error())
	case errors.Is(err, domain.ErrReturnSelfVerification):
		writeError(w, http.StatusForbidden, "self_verification_forbidden", err.Error())
	case errors.Is(err, domain.ErrReturnEvidenceChanged):
		writeError(w, http.StatusConflict, "evidence_changed", err.Error())
	case errors.Is(err, domain.ErrReturnExceedsTransfer):
		writeError(w, http.StatusUnprocessableEntity, "return_exceeds_transfer", err.Error())
	case errors.Is(err, domain.ErrReturnCurrencyMismatch):
		writeError(w, http.StatusUnprocessableEntity, "return_currency_mismatch", err.Error())
	case errors.Is(err, domain.ErrInvalidReturnEvidence):
		writeError(w, http.StatusBadRequest, "invalid_return_evidence", err.Error())
	case errors.Is(err, domain.ErrInvalidReturnBreakdown):
		writeError(w, http.StatusBadRequest, "invalid_return_breakdown", err.Error())
	case errors.Is(err, domain.ErrReturnBreakdownMismatch):
		writeError(w, http.StatusUnprocessableEntity, "breakdown_mismatch", err.Error())
	case errors.Is(err, domain.ErrReturnBreakdownChanged):
		writeError(w, http.StatusConflict, "breakdown_changed", err.Error())
	case errors.Is(err, domain.ErrReturnCorrectionConflict):
		writeError(w, http.StatusConflict, "correction_conflict", err.Error())
	default:
		h.log.Error("transfer return operation failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
	}
}

// ListTransferReturns handles GET /v1/treasury/transfers/{transferID}/returns: the original completion, the returns
// and the net economic position.
func (h *Handler) ListTransferReturns(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionViewPositions)
	if !ok {
		return
	}
	out, err := h.store.ListTransferReturns(r.Context(), transfer.TenantID, transfer.TransferID)
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// RecordTransferReturnEvidence handles POST /v1/treasury/transfers/{transferID}/returns/{returnID}/evidence.
func (h *Handler) RecordTransferReturnEvidence(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ReturnedAmount domain.Decimal `json:"returned_amount"`
		CurrencyCode   string         `json:"currency_code"`
		ValueDate      string         `json:"value_date"`
		EvidenceRef    string         `json:"evidence_ref"`
		Reason         string         `json:"reason"`

		// TR-05d3, optional together: the net amount credited and the fee withheld (0 stated, never assumed).
		NetCreditedAmount domain.Decimal `json:"net_credited_amount"`
		FeeWithheldAmount domain.Decimal `json:"fee_withheld_amount"`
		FeeBearer         string         `json:"fee_bearer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	amount, err := domain.ValidatePositiveMoney(req.ReturnedAmount)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_amount", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionResolveTransfer)
	if !ok {
		return
	}
	// The transfer's currency decides the precision; another currency is refused by the store.
	if strings.EqualFold(strings.TrimSpace(req.CurrencyCode), transfer.CurrencyCode) && !h.validateCurrencyPrecision(w, r, amount, transfer.CurrencyCode) {
		return
	}
	// TR-05d3: the breakdown is given whole or not at all; without it the return is corrected only after one is
	// recorded and verified (POST .../breakdown).
	var breakdown *domain.ReturnBreakdown
	if req.NetCreditedAmount != "" || req.FeeWithheldAmount != "" || strings.TrimSpace(req.FeeBearer) != "" {
		if !h.validBreakdownAmounts(w, r, req.NetCreditedAmount, req.FeeWithheldAmount, transfer.CurrencyCode) {
			return
		}
		breakdown = &domain.ReturnBreakdown{NetCreditedAmount: req.NetCreditedAmount, FeeWithheldAmount: req.FeeWithheldAmount, FeeBearer: req.FeeBearer}
	}
	out, err := h.store.RecordReturnEvidence(r.Context(), domain.RecordReturnEvidenceParams{
		TenantID: svcmiddleware.TenantFromContext(r.Context()), TransferID: transfer.TransferID, ReturnID: chi.URLParam(r, "returnID"),
		ReturnedAmount: req.ReturnedAmount, CurrencyCode: req.CurrencyCode, ValueDate: req.ValueDate, EvidenceRef: req.EvidenceRef,
		Reason: req.Reason, ActorPrincipalID: principalID, Breakdown: breakdown,
	})
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// VerifyTransferReturn handles POST /v1/treasury/transfers/{transferID}/returns/{returnID}/verify. The body names
// the evidence_version the verifier reviewed.
func (h *Handler) VerifyTransferReturn(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EvidenceVersion int `json:"evidence_version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.EvidenceVersion < 1 {
		writeError(w, http.StatusBadRequest, "missing_field", "evidence_version (the recording reviewed) is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionResolveTransfer)
	if !ok {
		return
	}
	out, err := h.store.VerifyTransferReturn(r.Context(), domain.VerifyReturnParams{
		TenantID: svcmiddleware.TenantFromContext(r.Context()), TransferID: transfer.TransferID, ReturnID: chi.URLParam(r, "returnID"),
		EvidenceVersion: req.EvidenceVersion, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// DisputeTransferReturn handles POST /v1/treasury/transfers/{transferID}/returns/{returnID}/dispute.
func (h *Handler) DisputeTransferReturn(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason is required")
		return
	}
	if len(req.Reason) > 1000 {
		writeError(w, http.StatusBadRequest, "invalid_field", "reason is at most 1000 characters")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionResolveTransfer)
	if !ok {
		return
	}
	out, err := h.store.DisputeTransferReturn(r.Context(), domain.DisputeReturnParams{
		TenantID: svcmiddleware.TenantFromContext(r.Context()), TransferID: transfer.TransferID, ReturnID: chi.URLParam(r, "returnID"),
		Reason: strings.TrimSpace(req.Reason), ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
